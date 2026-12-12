package account

import (
	"crypto/subtle"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/email"
	"github.com/kasuganosora/community/i18nz"
	"github.com/kasuganosora/community/log"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/systemsettings"
	"github.com/kasuganosora/community/utils"
	"github.com/pkg/errors"
	"gorm.io/gorm"
)

const (
	emailChangeMetaKey = "change_email_token"
	// Long enough for a mailbox round-trip. Registration and password-recovery
	// links expire after five minutes; those are too short once mail is slow.
	emailChangeTokenTTL = time.Hour
)

// emailChangePending is the address that will become current only after the
// matching confirmation link is used. A later request replaces this record,
// which makes every older link stop working.
type emailChangePending struct {
	Token    string `json:"token"`
	Email    string `json:"email"`
	ExpireAt int64  `json:"expire_at"`
}

type emailChangeRequest struct {
	Password          string `form:"password"           json:"password"`
	Email             string `form:"email"              json:"email"`
	EmailConfirmation string `form:"email_confirmation" json:"email_confirmation"`
	OTPAttempt        string `form:"otp_attempt"        json:"otp_attempt"`
}

var (
	errEmailChangeTokenRejected = errors.New("email change token rejected")
	errEmailChangeTaken         = errors.New("email change address taken")
)

// deliverEmailChange is the mail send used after a change is accepted.
// Tests replace it to count deliveries without an SMTP server.
var deliverEmailChange = email.SendHtmlTemplate

// RequestEmailChange handles POST /api/v1/accounts/me/email.
// It mails the new address and leaves the current address in place.
func RequestEmailChange(c *gin.Context) {
	var req emailChangeRequest
	if err := c.ShouldBind(&req); err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})

		return
	}

	next := strings.TrimSpace(req.Email)
	again := strings.TrimSpace(req.EmailConfirmation)
	if next == "" || again == "" {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "email is invalid"})

		return
	}

	if next != again {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "emails do not match"})

		return
	}

	if err := models.ValidateEmail(next); err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})

		return
	}

	blocked, blockErr := models.EmailDomainBlocked(db.GetDB(), next)
	if blockErr != nil {
		log.ErrorV(blockErr)
	} else if blocked {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error": "Validation failed: Email " + models.ErrEmailDomainBlocked.Error(),
			"field": "email",
		})

		return
	}

	actor := c.MustGet("user").(*models.User) //nolint:forcetypeassert

	var user models.User
	if err := db.GetDB().Where("id = ?", actor.Id).First(&user).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})

		return
	}

	secret := &models.UserSecretData{}
	if err := db.GetDB().Where("user_id = ?", user.Id).First(secret).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})

		return
	}

	if err := secret.CheckPassword(req.Password); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "old password is wrong"})

		return
	}

	if !RequireSecondFactorForSensitive(c, user.Id, req.OTPAttempt) {
		return
	}

	if emailMatchesAccount(&user, secret, next) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "email is unchanged"})

		return
	}

	// Limits run after the password check and before any write or delivery,
	// so a repeat inside the cooldown cannot replace the pending address.
	if !allowEmailChange(user.Id, next, c.ClientIP()) {
		c.Header("Retry-After", strconv.Itoa(int(emailChangeAccountWindow.Seconds())))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "rate limit exceeded"})

		return
	}

	pending := emailChangePending{
		Token:    utils.GetRandomString(32) + "-" + strconv.FormatUint(user.Id, 10) + "-" + uuid.NewString(),
		Email:    next,
		ExpireAt: time.Now().Add(emailChangeTokenTTL).Unix(),
	}

	err := db.GetDB().Transaction(func(tx *gorm.DB) error {
		if err := lockPersistentCredentialFamilies(tx, user.Id); err != nil {
			return err
		}

		taken, err := emailUsedByOther(tx, next, user.Id)
		if err != nil {
			return err
		}

		if taken {
			return errEmailChangeTaken
		}

		return models.SaveUserMeta(tx, user.Id, emailChangeMetaKey, pending)
	})
	if err != nil {
		if errors.Is(err, errEmailChangeTaken) {
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error": "email has been registered",
				"field": "email",
			})

			return
		}

		log.Error("store email change: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})

		return
	}

	if err := sendEmailChangeConfirmation(c, &user, pending); err != nil {
		log.Error("send email change confirmation: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to send confirmation email"})

		return
	}

	c.JSON(http.StatusOK, gin.H{"sent": true})
}

// ConfirmEmailChange handles GET /api/v1/accounts/email/confirm?token=...
// Only the token currently stored for that account, and only before it
// expires, changes the address. The link is then discarded.
func ConfirmEmailChange(c *gin.Context) {
	var req struct {
		Token string `form:"token"`
	}
	if err := c.ShouldBindQuery(&req); err != nil || req.Token == "" {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid token"})

		return
	}

	userID, ok := emailChangeUserID(req.Token)
	if !ok {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid token"})

		return
	}

	err := db.GetDB().Transaction(func(tx *gorm.DB) error {
		return commitEmailChange(tx, userID, req.Token, time.Now())
	})
	if err != nil {
		if errors.Is(err, errEmailChangeTokenRejected) {
			c.JSON(http.StatusNotFound, gin.H{"error": "invalid token"})

			return
		}

		if errors.Is(err, errEmailChangeTaken) {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "email has been registered"})

			return
		}

		log.Error("confirm email change: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})

		return
	}

	c.Redirect(http.StatusFound, systemsettings.GetBaseURL()+"/settings?section=security")
}

func commitEmailChange(tx *gorm.DB, userID uint64, rawToken string, now time.Time) error {
	if err := lockPersistentCredentialFamilies(tx, userID); err != nil {
		return err
	}

	current := &emailChangePending{}
	if err := models.GetUserMeta(tx, userID, emailChangeMetaKey, current); err != nil {
		if strings.Contains(err.Error(), "user meta not found") {
			return errEmailChangeTokenRejected
		}

		return err
	}

	if subtle.ConstantTimeCompare([]byte(current.Token), []byte(rawToken)) != 1 || current.ExpireAt < now.Unix() {
		return errEmailChangeTokenRejected
	}

	if err := models.ValidateEmail(current.Email); err != nil {
		return errEmailChangeTokenRejected
	}

	taken, err := emailUsedByOther(tx, current.Email, userID)
	if err != nil {
		return err
	}

	if taken {
		return errEmailChangeTaken
	}

	var secret models.UserSecretData
	if err := tx.Where("user_id = ?", userID).First(&secret).Error; err != nil {
		return err
	}

	encrypted, err := models.EncryptSecretValue(current.Email, secret.Salt)
	if err != nil {
		return err
	}

	res := tx.Model(&models.User{}).Where("id = ?", userID).Updates(map[string]any{
		"email_hash":       models.GetEmailHash(current.Email),
		"is_mail_verified": true,
	})
	if res.Error != nil {
		if emailHashConflict(res.Error) {
			return errEmailChangeTaken
		}

		return res.Error
	}

	if res.RowsAffected != 1 {
		return errEmailChangeTokenRejected
	}

	// Updates skips the encrypt hook. EncryptSecretValue matches BeforeSave.
	res = tx.Model(&models.UserSecretData{}).Where("user_id = ?", userID).Update("email", encrypted)
	if res.Error != nil {
		return res.Error
	}

	if res.RowsAffected != 1 {
		return errors.New("email update did not apply")
	}

	if err := models.SaveUserMeta(tx, userID, emailChangeMetaKey, nil); err != nil {
		return err
	}

	return nil
}

func sendEmailChangeConfirmation(c *gin.Context, user *models.User, pending emailChangePending) error {
	acceptLanguage := c.GetHeader("Accept-Language")
	if lang, ok := user.Properties["language"].(string); ok && lang != "" {
		acceptLanguage = lang
	}

	siteName := systemsettings.GetString(systemsettings.KeyTitle, "Community")
	confirmURL := strings.TrimRight(systemsettings.GetBaseURL(), "/") + "/api/v1/accounts/email/confirm?token=" + url.QueryEscape(pending.Token)
	data := map[string]any{
		"UserName": user.UserName,
		"SiteName": siteName,
		"URL":      confirmURL,
	}
	subject := i18nz.GetLocalizer("", acceptLanguage).T("change_email_subject", data, i18nz.O{
		Key:   "Default",
		Value: "[" + siteName + "] Confirm your new email address",
	})
	text := "Confirm your new email address by opening this link: " + confirmURL +
		"\n\nThe current address stays in place until you confirm. If you did not ask for this, ignore this message."
	templateName := i18nz.GetMailTemplateName(acceptLanguage, "change_email")

	return deliverEmailChange(pending.Email, "", "", subject, text, templateName, data)
}

func emailChangeUserID(token string) (uint64, bool) {
	parts := strings.Split(token, "-")
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		return 0, false
	}

	id, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil || id == 0 {
		return 0, false
	}

	return id, true
}

func emailMatchesAccount(user *models.User, secret *models.UserSecretData, email string) bool {
	if user.EmailHash == models.GetEmailHash(email) {
		return true
	}

	if lower := strings.ToLower(email); lower != email && user.EmailHash == models.GetEmailHash(lower) {
		return true
	}

	plain, err := models.DecryptSecretValue(secret.Email, secret.Salt)
	if err != nil {
		return false
	}

	return strings.EqualFold(strings.TrimSpace(plain), email)
}

func emailUsedByOther(tx *gorm.DB, email string, self uint64) (bool, error) {
	hashes := []string{models.GetEmailHash(email)}
	if lower := strings.ToLower(email); lower != email {
		hashes = append(hashes, models.GetEmailHash(lower))
	}

	var n int64
	err := tx.Model(&models.User{}).Where("email_hash IN ? AND id <> ?", hashes, self).Count(&n).Error

	return n > 0, err
}

func emailHashConflict(err error) bool {
	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate")
}
