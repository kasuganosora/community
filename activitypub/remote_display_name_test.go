package activitypub

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/models"
	"github.com/stretchr/testify/require"
)

func TestRemoteDisplayNameTruncatesByRuneCount(t *testing.T) {
	asciiLong := strings.Repeat("a", 200)
	require.Equal(t, strings.Repeat("a", maxRemoteDisplayNameRunes), remoteDisplayName(asciiLong))
	require.Equal(t, maxRemoteDisplayNameRunes, utf8.RuneCountInString(remoteDisplayName(asciiLong)))

	cjkLong := strings.Repeat("猫", 200)
	gotCJK := remoteDisplayName(cjkLong)
	require.Equal(t, strings.Repeat("猫", maxRemoteDisplayNameRunes), gotCJK)
	require.Equal(t, maxRemoteDisplayNameRunes, utf8.RuneCountInString(gotCJK))
	require.True(t, utf8.ValidString(gotCJK))

	emojiLong := strings.Repeat("😀", 200)
	gotEmoji := remoteDisplayName(emojiLong)
	require.Equal(t, strings.Repeat("😀", maxRemoteDisplayNameRunes), gotEmoji)
	require.Equal(t, maxRemoteDisplayNameRunes, utf8.RuneCountInString(gotEmoji))
	require.True(t, utf8.ValidString(gotEmoji))

	exact := strings.Repeat("名", maxRemoteDisplayNameRunes)
	require.Equal(t, exact, remoteDisplayName(exact))

	short := "Alice 猫😀"
	require.Equal(t, short, remoteDisplayName(short))
	require.Equal(t, "", remoteDisplayName(""))
}

func TestRemoteAccountDisplayNameIsTruncatedOnCreateAndRefresh(t *testing.T) {
	conn := emojiDB(t)
	longASCII := strings.Repeat("n", 180)
	account, err := createRemoteAccount(conn, &Actor{
		ID:                "https://remote.example/users/long-name",
		PreferredUsername: "long-name",
		Name:              longASCII,
	})
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("n", maxRemoteDisplayNameRunes), account.DisplayName)

	longCJK := strings.Repeat("猫", 180)
	require.NoError(t, applyActorProfile(conn, &account, &Actor{
		ID:                account.OriginId,
		PreferredUsername: "long-name",
		Name:              longCJK,
	}))
	require.Equal(t, strings.Repeat("猫", maxRemoteDisplayNameRunes), account.DisplayName)
	require.True(t, utf8.ValidString(account.DisplayName))

	exact := strings.Repeat("x", maxRemoteDisplayNameRunes)
	require.NoError(t, applyActorProfile(conn, &account, &Actor{
		ID:                account.OriginId,
		PreferredUsername: "long-name",
		Name:              exact,
	}))
	require.Equal(t, exact, account.DisplayName)
}

func TestInboundActorUpdateTruncatesDisplayName(t *testing.T) {
	conn := emojiDB(t)
	actor, err := createRemoteAccount(conn, &Actor{
		ID:                "https://remote.example/users/update-name",
		PreferredUsername: "update-name",
		Name:              "Old",
	})
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), actorKey, actor.OriginId)
	longEmoji := strings.Repeat("😀", 180)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	handleUpdateActivity(ctx, c, map[string]any{"object": map[string]any{
		"id":   actor.OriginId,
		"type": "Person",
		"name": longEmoji,
	}}, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	var saved models.Account
	require.NoError(t, conn.First(&saved, actor.Id).Error)
	require.Equal(t, strings.Repeat("😀", maxRemoteDisplayNameRunes), saved.DisplayName)
	require.True(t, utf8.ValidString(saved.DisplayName))
}
