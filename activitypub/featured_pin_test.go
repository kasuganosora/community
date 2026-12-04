package activitypub

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/kasuganosora/community/db/database"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/tests/pgtest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

// sqlCapture records statements GORM actually sends. Featured Add/Remove must
// write pin_statuses and must not update a statuses.pinned column.
type sqlCapture struct {
	mu    sync.Mutex
	stmts []string
}

func (c *sqlCapture) LogMode(logger.LogLevel) logger.Interface      { return c }
func (c *sqlCapture) Info(context.Context, string, ...interface{})  {}
func (c *sqlCapture) Warn(context.Context, string, ...interface{})  {}
func (c *sqlCapture) Error(context.Context, string, ...interface{}) {}
func (c *sqlCapture) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	c.mu.Lock()
	c.stmts = append(c.stmts, sql)
	c.mu.Unlock()
}

func (c *sqlCapture) containsPinnedStatusUpdate() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, stmt := range c.stmts {
		lower := strings.ToLower(stmt)
		if strings.Contains(lower, "update") && strings.Contains(lower, "statuses") && strings.Contains(lower, "pinned") && !strings.Contains(lower, "pinned_reply") {
			return stmt
		}
	}
	return ""
}

func featuredPinDB(t *testing.T) (*gorm.DB, *sqlCapture) {
	t.Helper()
	capture := &sqlCapture{}
	conn, err := pgtest.GormOpen(t, sqlite.Open(":memory:"), &gorm.Config{Logger: capture})
	require.NoError(t, err)
	modelsToMigrate := []any{&models.Account{}, &models.Status{}, &models.StatusContent{}, &models.PinStatus{}}
	if conn.Dialector.Name() == "sqlite" {
		for _, model := range modelsToMigrate {
			stmt := &gorm.Statement{DB: conn}
			require.NoError(t, stmt.Parse(model))
			for _, field := range stmt.Schema.Fields {
				if field.AutoIncrement {
					field.DataType = schema.Int
				}
			}
		}
	}
	require.NoError(t, conn.AutoMigrate(modelsToMigrate...))
	previous := database.GetDB()
	database.SetTestDB(conn)
	t.Cleanup(func() { database.SetTestDB(previous) })
	return conn, capture
}

func TestFeaturedAddAndRemoveWritePinStatuses(t *testing.T) {
	conn, capture := featuredPinDB(t)
	gin.SetMode(gin.TestMode)
	domain := "remote.example"
	actorURI := "https://remote.example/users/alice"
	objectURI := "https://remote.example/users/alice/statuses/1"
	owner := &models.Account{Username: "alice", Domain: &domain, OriginId: actorURI}
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Create(owner).Error)
	origin := objectURI
	status := &models.Status{AccountId: owner.Id, Domain: &domain, OriginUri: &origin, Visibility: models.StatusVisibilityPublic}
	require.NoError(t, conn.Session(&gorm.Session{SkipHooks: true}).Create(status).Error)

	ctx := context.WithValue(context.Background(), actorKey, actorURI)
	add := map[string]any{
		"type":   "Add",
		"actor":  actorURI,
		"object": objectURI,
		"target": actorURI + "/collections/featured",
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/inbox", nil)
	handleAddActivity(ctx, c, add, nil)
	require.Equal(t, 200, w.Code)

	var pins []models.PinStatus
	require.NoError(t, conn.Where("account_id = ? AND status_id = ?", owner.Id, status.Id).Find(&pins).Error)
	require.Len(t, pins, 1)
	capture.mu.Lock()
	require.NotEmpty(t, capture.stmts)
	capture.mu.Unlock()
	require.Empty(t, capture.containsPinnedStatusUpdate())

	remove := map[string]any{
		"type":   "Remove",
		"actor":  actorURI,
		"object": objectURI,
		"target": actorURI + "/collections/featured",
	}
	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/inbox", nil)
	handleRemoveActivity(ctx, c, remove, nil)
	require.Equal(t, 200, w.Code)
	var left int64
	require.NoError(t, conn.Model(&models.PinStatus{}).Where("account_id = ? AND status_id = ?", owner.Id, status.Id).Count(&left).Error)
	require.Zero(t, left)
	require.Empty(t, capture.containsPinnedStatusUpdate())
}
