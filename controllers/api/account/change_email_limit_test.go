package account

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/kasuganosora/community/middleware"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestEmailChangeRedisBucketSurvivesMinuteExpiry(t *testing.T) {
	cases := []struct {
		name string
		cfg  middleware.RateLimiterConfig
		key  string
	}{
		{name: "account", cfg: emailChangeAccountConfig(), key: "emailchange:user:7"},
		{name: "destination", cfg: emailChangeDestinationConfig(), key: "emailchange:email:abc"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = client.Close() })

			lim := middleware.NewRedisRateLimiter(client, tc.cfg)
			require.True(t, lim.Allow(tc.key))
			require.False(t, lim.Allow(tc.key))
			require.Greater(t, mr.TTL(tc.key), 9*time.Minute)

			// The shared script used to EXPIRE every bucket after 60s. That
			// deletes this key and the next request is treated as a full bucket.
			mr.FastForward(2 * time.Minute)
			require.False(t, lim.Allow(tc.key))
		})
	}
}
