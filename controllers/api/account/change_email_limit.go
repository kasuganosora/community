package account

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kasuganosora/community/middleware"
)

const (
	// One accepted change per account, and one message per destination
	// address, inside this window. Burst is 1, so a repeat click does not
	// send another message or replace the pending address.
	emailChangeAccountWindow     = 10 * time.Minute
	emailChangeDestinationWindow = 10 * time.Minute

	// Same token bucket as the unauthenticated password-reset IP limit:
	// burst of 6, then 6 per minute.
	emailChangeIPBurst     = 6
	emailChangeIPPerMinute = 6
)

var (
	emailChangeLimitMu     sync.Mutex
	emailChangeAccount     middleware.RateLimiter
	emailChangeDestination middleware.RateLimiter
	emailChangeIP          middleware.RateLimiter
)

func emailChangeLimiters() (account, destination, ip middleware.RateLimiter) {
	emailChangeLimitMu.Lock()
	defer emailChangeLimitMu.Unlock()

	if emailChangeAccount == nil {
		emailChangeAccount = newEmailChangeLimiter(emailChangeAccountConfig())
		emailChangeDestination = newEmailChangeLimiter(emailChangeDestinationConfig())
		emailChangeIP = newEmailChangeLimiter(emailChangeIPConfig())
	}

	return emailChangeAccount, emailChangeDestination, emailChangeIP
}

// The shared Redis token bucket expires after 60s unless a limiter asks for
// longer. Account and destination windows are 10 minutes, so their keys must
// live at least that long; a vanished key is treated as a full bucket.
func emailChangeAccountConfig() middleware.RateLimiterConfig {
	return middleware.RateLimiterConfig{
		GlobalRPS:      1 / emailChangeAccountWindow.Seconds(),
		GlobalBurst:    1,
		RedisBucketTTL: emailChangeAccountWindow,
	}
}

func emailChangeDestinationConfig() middleware.RateLimiterConfig {
	return middleware.RateLimiterConfig{
		GlobalRPS:      1 / emailChangeDestinationWindow.Seconds(),
		GlobalBurst:    1,
		RedisBucketTTL: emailChangeDestinationWindow,
	}
}

// IP refills a burst of 6 within a minute, which fits the default 60s Redis TTL.
func emailChangeIPConfig() middleware.RateLimiterConfig {
	return middleware.RateLimiterConfig{
		GlobalRPS:   float64(emailChangeIPPerMinute) / 60,
		GlobalBurst: emailChangeIPBurst,
	}
}

func newEmailChangeLimiter(cfg middleware.RateLimiterConfig) middleware.RateLimiter {
	if rc := middleware.GetRedisClient(); rc != nil {
		return middleware.NewRedisRateLimiter(rc, cfg)
	}

	return middleware.NewMemoryRateLimiter(cfg)
}

// resetEmailChangeLimitersForTest installs fresh in-memory buckets.
func resetEmailChangeLimitersForTest() {
	emailChangeLimitMu.Lock()
	defer emailChangeLimitMu.Unlock()

	emailChangeAccount = middleware.NewMemoryRateLimiter(emailChangeAccountConfig())
	emailChangeDestination = middleware.NewMemoryRateLimiter(emailChangeDestinationConfig())
	emailChangeIP = middleware.NewMemoryRateLimiter(emailChangeIPConfig())
}

// allowEmailChange reports whether this account, destination and client may
// send another confirmation. A false result must not send mail or replace
// the pending address. Passing a check consumes that bucket.
func allowEmailChange(userID uint64, email, ip string) bool {
	account, destination, ipLimit := emailChangeLimiters()
	if !account.Allow("emailchange:user:" + strconv.FormatUint(userID, 10)) {
		return false
	}

	if !destination.Allow("emailchange:email:" + emailChangeDestinationKey(email)) {
		return false
	}

	if !ipLimit.Allow("emailchange:ip:" + ip) {
		return false
	}

	return true
}

func emailChangeDestinationKey(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))

	return hex.EncodeToString(sum[:])
}
