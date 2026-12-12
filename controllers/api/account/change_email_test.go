package account

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/kasuganosora/community/config"
	"github.com/kasuganosora/community/models"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type emailChangeFixture struct {
	*tfEnv
	sent *[]string
}

func (e *emailChangeFixture) emailsSent() []string {
	if e.sent == nil || *e.sent == nil {
		return nil
	}

	return *e.sent
}

func setupEmailChange(t *testing.T) *emailChangeFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	resetEmailChangeLimitersForTest()
	previousKey := config.C.EncryptedKey
	config.C.EncryptedKey = ""
	previousSend := deliverEmailChange
	sent := []string{}
	deliverEmailChange = func(to, _, _, _, _, _ string, _ map[string]any) error {
		sent = append(sent, to)

		return nil
	}
	t.Cleanup(func() {
		config.C.EncryptedKey = previousKey
		deliverEmailChange = previousSend
	})

	e := newTwoFactorEnv(t)
	require.NoError(t, e.conn.AutoMigrate(&models.UserMeta{}))
	setAccountEmail(t, e.conn, e.u.Id, "owner@example.test")

	return &emailChangeFixture{tfEnv: e, sent: &sent}
}

func setAccountEmail(t *testing.T, conn *gorm.DB, userID uint64, email string) {
	t.Helper()
	require.NoError(t, conn.Model(&models.User{}).Where("id = ?", userID).Update("email_hash", models.GetEmailHash(email)).Error)
	require.NoError(t, conn.Model(&models.UserSecretData{}).Where("user_id = ?", userID).Update("email", email).Error)
}

func addEmailUser(t *testing.T, conn *gorm.DB, id uint64, name, email string) (*models.User, *models.Account) {
	t.Helper()
	user := &models.User{Id: id, UserName: name, EmailHash: models.GetEmailHash(email), Status: models.UserStatusNormal}
	require.NoError(t, conn.Create(user).Error)
	password, err := models.EncryptPassword("correct-password", "salt")
	require.NoError(t, err)
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Create(&models.UserSecretData{
		UserId: id, Password: password, Salt: "salt", Email: email,
	}).Error)
	account := &models.Account{Id: id, UserId: id, Username: name}
	require.NoError(t, conn.Create(account).Error)

	return user, account
}

func callEmailChange(user *models.User, account *models.Account, body map[string]any, ip string) (int, map[string]any) {
	encoded, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/accounts/me/email", bytes.NewReader(encoded))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.RemoteAddr = ip + ":40000"
	c.Set("user", user)
	c.Set("account", account)
	RequestEmailChange(c)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)

	return w.Code, out
}

func callConfirmEmail(token string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/accounts/email/confirm?token="+url.QueryEscape(token), nil)
	ConfirmEmailChange(c)

	return w
}

func storedEmail(t *testing.T, conn *gorm.DB, userID uint64) (hash, email string) {
	t.Helper()
	var user models.User
	require.NoError(t, conn.First(&user, userID).Error)
	var secret models.UserSecretData
	require.NoError(t, conn.Where("user_id = ?", userID).First(&secret).Error)

	return user.EmailHash, secret.Email
}

func pendingChange(t *testing.T, conn *gorm.DB, userID uint64) emailChangePending {
	t.Helper()
	var pending emailChangePending
	require.NoError(t, models.GetUserMeta(conn, userID, emailChangeMetaKey, &pending))

	return pending
}

func changeBody(email, confirm string) map[string]any {
	return map[string]any{
		"password":           "correct-password",
		"email":              email,
		"email_confirmation": confirm,
	}
}

func TestEmailChange_PendingUntilConfirmation(t *testing.T) {
	e := setupEmailChange(t)
	code, body := callEmailChange(e.u, e.a, changeBody("next@example.test", "next@example.test"), "203.0.113.10")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, []string{"next@example.test"}, e.emailsSent())

	hash, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
	require.Equal(t, "owner@example.test", email)
	pending := pendingChange(t, e.conn, e.u.Id)
	require.Equal(t, "next@example.test", pending.Email)
	require.Greater(t, pending.ExpireAt, time.Now().Unix())
}

func TestEmailChange_ConfirmationAppliesNewEmail(t *testing.T) {
	e := setupEmailChange(t)
	code, body := callEmailChange(e.u, e.a, changeBody("next@example.test", "next@example.test"), "203.0.113.11")
	require.Equal(t, http.StatusOK, code, body)
	pending := pendingChange(t, e.conn, e.u.Id)

	w := callConfirmEmail(pending.Token)
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	require.Contains(t, w.Header().Get("Location"), "/settings?section=security")

	hash, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("next@example.test"), hash)
	require.Equal(t, "next@example.test", email)
	var user models.User
	require.NoError(t, e.conn.First(&user, e.u.Id).Error)
	require.True(t, user.IsMailVerified)

	err := models.GetUserMeta(e.conn, e.u.Id, emailChangeMetaKey, &emailChangePending{})
	require.Error(t, err)

	again := callConfirmEmail(pending.Token)
	require.NotEqual(t, http.StatusFound, again.Code)
	hash, email = storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("next@example.test"), hash)
	require.Equal(t, "next@example.test", email)
}

func TestEmailChange_RejectsMismatchInvalidAndCurrent(t *testing.T) {
	e := setupEmailChange(t)
	cases := []struct {
		name  string
		email string
		again string
		want  string
	}{
		{name: "mismatch", email: "next@example.test", again: "other@example.test", want: "emails do not match"},
		{name: "invalid", email: "not-an-email", again: "not-an-email", want: "email is invalid"},
		{name: "same", email: "Owner@Example.test", again: "Owner@Example.test", want: "email is unchanged"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := callEmailChange(e.u, e.a, changeBody(tc.email, tc.again), "203.0.113.12")
			require.Equal(t, http.StatusUnprocessableEntity, code, body)
			require.Equal(t, tc.want, body["error"])
			require.Empty(t, e.emailsSent())
			hash, email := storedEmail(t, e.conn, e.u.Id)
			require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
			require.Equal(t, "owner@example.test", email)
			err := models.GetUserMeta(e.conn, e.u.Id, emailChangeMetaKey, &emailChangePending{})
			require.Error(t, err)
		})
	}
}

func TestEmailChange_RejectsAddressAlreadyUsed(t *testing.T) {
	e := setupEmailChange(t)
	_, _ = addEmailUser(t, e.conn, 40, "other", "taken@example.test")

	code, body := callEmailChange(e.u, e.a, changeBody("taken@example.test", "taken@example.test"), "203.0.113.13")
	require.Equal(t, http.StatusUnprocessableEntity, code, body)
	require.Equal(t, "email has been registered", body["error"])
	require.Empty(t, e.emailsSent())
	hash, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
	require.Equal(t, "owner@example.test", email)
}

func TestEmailChange_OldTokenCannotOverrideNewerRequest(t *testing.T) {
	e := setupEmailChange(t)
	code, body := callEmailChange(e.u, e.a, changeBody("first@example.test", "first@example.test"), "203.0.113.14")
	require.Equal(t, http.StatusOK, code, body)
	first := pendingChange(t, e.conn, e.u.Id)

	resetEmailChangeLimitersForTest()
	code, body = callEmailChange(e.u, e.a, changeBody("second@example.test", "second@example.test"), "203.0.113.14")
	require.Equal(t, http.StatusOK, code, body)
	second := pendingChange(t, e.conn, e.u.Id)
	require.NotEqual(t, first.Token, second.Token)
	require.Equal(t, []string{"first@example.test", "second@example.test"}, e.emailsSent())

	stale := callConfirmEmail(first.Token)
	require.Equal(t, http.StatusNotFound, stale.Code, stale.Body.String())
	hash, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
	require.Equal(t, "owner@example.test", email)

	fresh := callConfirmEmail(second.Token)
	require.Equal(t, http.StatusFound, fresh.Code, fresh.Body.String())
	hash, email = storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("second@example.test"), hash)
	require.Equal(t, "second@example.test", email)
}

func TestEmailChange_ExpiredAndUnknownTokensDoNotApply(t *testing.T) {
	e := setupEmailChange(t)
	expired := emailChangePending{
		Token:    "abcdefghijklmnopqrstuvwxyz012345-" + strconv.FormatUint(e.u.Id, 10) + "-" + uuid.NewString(),
		Email:    "expired@example.test",
		ExpireAt: time.Now().Add(-time.Minute).Unix(),
	}
	require.NoError(t, models.SaveUserMeta(e.conn, e.u.Id, emailChangeMetaKey, expired))

	w := callConfirmEmail(expired.Token)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	hash, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
	require.Equal(t, "owner@example.test", email)

	unknown := "abcdefghijklmnopqrstuvwxyz012345-" + strconv.FormatUint(e.u.Id, 10) + "-" + uuid.NewString()
	w = callConfirmEmail(unknown)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	hash, email = storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, "owner@example.test", email)
	require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
	require.Equal(t, "expired@example.test", pendingChange(t, e.conn, e.u.Id).Email)

	w = callConfirmEmail("not-a-token")
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	hash, _ = storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
}

func TestEmailChange_RepeatInsideCooldownDoesNotSend(t *testing.T) {
	e := setupEmailChange(t)
	code, body := callEmailChange(e.u, e.a, changeBody("first@example.test", "first@example.test"), "203.0.113.20")
	require.Equal(t, http.StatusOK, code, body)

	code, body = callEmailChange(e.u, e.a, changeBody("second@example.test", "second@example.test"), "203.0.113.20")
	require.Equal(t, http.StatusTooManyRequests, code, body)
	require.Equal(t, "rate limit exceeded", body["error"])
	require.Equal(t, []string{"first@example.test"}, e.emailsSent())
	require.Equal(t, "first@example.test", pendingChange(t, e.conn, e.u.Id).Email)
	_, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, "owner@example.test", email)
}

func TestEmailChange_DestinationAndIPLimitsStopRepeatSends(t *testing.T) {
	e := setupEmailChange(t)
	otherUser, otherAccount := addEmailUser(t, e.conn, 41, "other", "other@example.test")

	code, body := callEmailChange(e.u, e.a, changeBody("shared@example.test", "shared@example.test"), "203.0.113.30")
	require.Equal(t, http.StatusOK, code, body)
	code, body = callEmailChange(otherUser, otherAccount, changeBody("shared@example.test", "shared@example.test"), "203.0.113.31")
	require.Equal(t, http.StatusTooManyRequests, code, body)
	require.Equal(t, []string{"shared@example.test"}, e.emailsSent())
	_, email := storedEmail(t, e.conn, otherUser.Id)
	require.Equal(t, "other@example.test", email)

	resetEmailChangeLimitersForTest()
	*e.sent = nil
	for i := 0; i < emailChangeIPBurst; i++ {
		id := uint64(100 + i)
		user, account := addEmailUser(t, e.conn, id, "ip"+strconv.Itoa(i), "ip"+strconv.Itoa(i)+"@example.test")
		code, body = callEmailChange(user, account, changeBody("dest"+strconv.Itoa(i)+"@example.test", "dest"+strconv.Itoa(i)+"@example.test"), "203.0.113.40")
		require.Equal(t, http.StatusOK, code, body)
	}
	blockedUser, blockedAccount := addEmailUser(t, e.conn, 180, "blocked", "blocked@example.test")
	code, body = callEmailChange(blockedUser, blockedAccount, changeBody("last@example.test", "last@example.test"), "203.0.113.40")
	require.Equal(t, http.StatusTooManyRequests, code, body)
	require.Len(t, e.emailsSent(), emailChangeIPBurst)
	_, email = storedEmail(t, e.conn, blockedUser.Id)
	require.Equal(t, "blocked@example.test", email)
}

func TestEmailChange_RequiresPasswordAndSecondFactor(t *testing.T) {
	e := setupEmailChange(t)
	code, body := callEmailChange(e.u, e.a, map[string]any{
		"password":           "wrong-password",
		"email":              "next@example.test",
		"email_confirmation": "next@example.test",
	}, "203.0.113.50")
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Equal(t, "old password is wrong", body["error"])
	require.Empty(t, e.emailsSent())

	enabledAt := time.Now()
	require.NoError(t, e.conn.Create(&models.UserTwoFactor{
		UserId: e.u.Id, Secret: "enabled", EnabledAt: &enabledAt,
	}).Error)
	code, body = callEmailChange(e.u, e.a, changeBody("next@example.test", "next@example.test"), "203.0.113.50")
	require.Equal(t, http.StatusForbidden, code, body)
	require.Equal(t, "two_factor_required", body["error"])
	require.Empty(t, e.emailsSent())
	_, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, "owner@example.test", email)
}

func TestEmailChange_TakenAddressCannotBeConfirmedLater(t *testing.T) {
	e := setupEmailChange(t)
	code, body := callEmailChange(e.u, e.a, changeBody("later@example.test", "later@example.test"), "203.0.113.60")
	require.Equal(t, http.StatusOK, code, body)
	pending := pendingChange(t, e.conn, e.u.Id)
	_, _ = addEmailUser(t, e.conn, 42, "racer", "later@example.test")

	w := callConfirmEmail(pending.Token)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	hash, email := storedEmail(t, e.conn, e.u.Id)
	require.Equal(t, models.GetEmailHash("owner@example.test"), hash)
	require.Equal(t, "owner@example.test", email)
}
