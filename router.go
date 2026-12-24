package community

import (
	"fmt"
	"github.com/gin-gonic/gin"
	"github.com/kasuganosora/community/activitypub"
	"github.com/kasuganosora/community/controllers"
	"github.com/kasuganosora/community/controllers/api/account"
	"github.com/kasuganosora/community/controllers/api/admin"
	appealapi "github.com/kasuganosora/community/controllers/api/appeal"
	"github.com/kasuganosora/community/controllers/api/common"
	"github.com/kasuganosora/community/controllers/api/contact"
	"github.com/kasuganosora/community/controllers/api/conversation"
	"github.com/kasuganosora/community/controllers/api/favourite"
	"github.com/kasuganosora/community/controllers/api/filter"
	"github.com/kasuganosora/community/controllers/api/follow_request"
	group2 "github.com/kasuganosora/community/controllers/api/group"
	historyapi "github.com/kasuganosora/community/controllers/api/history"
	"github.com/kasuganosora/community/controllers/api/instance"
	"github.com/kasuganosora/community/controllers/api/list"
	"github.com/kasuganosora/community/controllers/api/marker"
	"github.com/kasuganosora/community/controllers/api/media"
	"github.com/kasuganosora/community/controllers/api/oauth"
	passkeyapi "github.com/kasuganosora/community/controllers/api/passkey"
	report2 "github.com/kasuganosora/community/controllers/api/report"
	"github.com/kasuganosora/community/controllers/api/rule"
	"github.com/kasuganosora/community/controllers/api/search"
	"github.com/kasuganosora/community/controllers/api/status"
	"github.com/kasuganosora/community/controllers/api/streaming"
	"github.com/kasuganosora/community/controllers/api/timelines"
	transferapi "github.com/kasuganosora/community/controllers/api/transfer"
	"github.com/kasuganosora/community/controllers/api/trends"
	"github.com/kasuganosora/community/defaultassets"
	"github.com/kasuganosora/community/defaultavatar"
	"github.com/kasuganosora/community/emojiasset"
	"github.com/kasuganosora/community/linkcard"
	applog "github.com/kasuganosora/community/log"
	"github.com/kasuganosora/community/matrix"
	"github.com/kasuganosora/community/matrix/homeserver"
	_ "github.com/kasuganosora/community/mediablur"
	mediaproxyserve "github.com/kasuganosora/community/mediaproxy/serve"
	"github.com/kasuganosora/community/middleware"
	"github.com/kasuganosora/community/models"
	"github.com/kasuganosora/community/resilience"
	"github.com/kasuganosora/community/seo"
	"net/http"
)

// SetRouter registers all HTTP routes on the given Gin engine/router group.
//
// 中间件架构说明（重要）:
// Gin 的 RouterGroup.Use() 会就地追加中间件到同一个组对象上，因此连续在
// 同一个变量上调用 .Use(...) 会导致中间件累积泄露到后续所有路由。
// 为了避免该问题，本函数中每一个需要独立中间件链的子组都通过
// RouterGroup.Group("", middlewares...) 创建新的、独立的组对象，
// 而不是复用同一个变量再追加。这保证了每条路由只会执行它应当执行的中间件。
//
// 控制器使用 AbortPanic()（panic(abortSentinel)）作为控制流，用来自动
// 终止 handler 执行并返回已写入的 HTTP 响应。AbortRecoveryMiddleware
// 捕获该哨兵 panic 并静默吞掉，防止 gin.Recovery() 记录虚假的堆栈日志。
// 必须在 gin.Recovery() 之后注册（即成为更内层的中间件），使其 defer
// 先于 gin.Recovery 的 recover 执行。
func SetRouter(app gin.IRouter) {
	app.Use(controllers.AbortRecoveryMiddleware())

	// 全局：自毁模式信息头
	app.Use(middleware.SelfDestructInfoMiddleware())

	// 全局：自毁模式下的写操作限制（必须在业务路由之前应用）
	app.Use(middleware.SelfDestructMiddleware())
	app.Use(activitypub.ImportedWebAliases())

	// Uploaded media files (URLs built by serializer.ToMediaAttachment).
	registerPublicFileRoutes(app)

	apiGroup := app.Group("/api")
	apiGroup.Use(middleware.AdaptiveOverloadMiddleware(resilience.VegasConfig{
		MinLimit:     64,
		MaxLimit:     2048,
		InitialLimit: 256,
	}))
	apiGroup.Use(middleware.AttachFilterContext())

	// API v1 - Mastodon 标准 API
	v1ApiGroup := apiGroup.Group("/v1")

	// API v2 - 仅用于确实有 v2 版本的接口
	v2ApiGroup := apiGroup.Group("/v2")

	v2ApiGroup.GET("/instance", common.GetInstanceDetail)
	v2ApiGroup.GET("/instance/rules", rule.List)
	v2ApiGroup.GET("/instance/rules/:id", rule.Get)

	// ===== 公开接口（无需认证）=====

	// Instance 信息（v1 为旧版文档，v2 为新版文档）
	v1ApiGroup.GET("/instance", common.GetInstanceV1)
	// Mastodon serves the rules under v1; they were only registered on v2.
	v1ApiGroup.GET("/instance/rules", rule.List)
	v1ApiGroup.GET("/instance/visitor_policy", VisitorContentPolicy)

	// OAuth 应用注册
	v1ApiGroup.POST("/apps", oauth.CreateApp)
	v1ApiGroup.GET("/apps/verify_credentials", middleware.ApplicationAuthMiddleware(), middleware.CheckAuthMiddleware(), oauth.VerifyCredentials)

	// Captcha 配置
	v1ApiGroup.GET("/captcha/config", common.GetCaptchaConfig)
	v1ApiGroup.GET("/captcha/providers", common.GetCaptchaProviders)
	v1ApiGroup.POST("/captcha/local/start", common.LocalCaptchaStart)
	v1ApiGroup.GET("/captcha/local/:id/frame", common.LocalCaptchaFrame)
	v1ApiGroup.POST("/captcha/local/:id/verify", common.LocalCaptchaVerify)

	// OAuth 端点（Mastodon 授权码 + Misskey OAuth / IndieAuth 的 code、state、iss）
	oauthGroup := app.Group("/oauth")
	oauthGroup.GET("/authorize", middleware.AuthMiddleware(), oauth.AuthorizePage)
	oauthGroup.POST("/authorize", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware(), oauth.Authorize)
	oauthGroup.POST("/token", oauth.Token)
	oauthGroup.POST("/revoke", oauth.Revoke)

	// RFC 8414. Mastodon 客户端和 Misskey OAuth 都从这里发现端点。
	app.GET("/.well-known/oauth-authorization-server", oauth.AuthorizationServerMetadata)

	// MiAuth：回调格式是 callback?session=<session>
	app.GET("/miauth/:session", middleware.AuthMiddleware(), oauth.MiAuthPage)
	app.POST("/miauth/:session", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware(), oauth.MiAuthDecision)
	apiGroup.POST("/miauth/:session/check", oauth.MiAuthCheck)
	// 旧版 Misskey：回调格式是 callbackUrl?token=<session>
	apiGroup.POST("/app/create", oauth.MisskeyCreateApp)
	apiGroup.POST("/auth/session/generate", oauth.MisskeyGenerateSession)
	apiGroup.POST("/auth/session/userkey", oauth.MisskeyUserKey)
	app.GET("/auth/:token", middleware.AuthMiddleware(), oauth.LegacyAuthPage)
	app.POST("/auth/:token", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware(), oauth.LegacyAuthDecision)

	// 通行密钥（WebAuthn）。登录无需已有会话；注册和列表需要。
	v1ApiGroup.POST("/auth/passkey/login/begin", passkeyapi.LoginBegin)
	v1ApiGroup.POST("/auth/passkey/login/finish", passkeyapi.LoginFinish)

	// ===== ActivityPub 联邦端点 =====
	// WebFinger / NodeInfo
	app.GET("/robots.txt", RobotsTxt)
	app.HEAD("/robots.txt", RobotsTxt)
	app.GET("/sitemap.xml", seo.Serve)
	app.HEAD("/sitemap.xml", seo.Serve)
	seo.RegisterRoutes(app)
	app.GET("/.well-known/webfinger", activitypub.WebFinger)
	app.GET("/.well-known/host-meta", activitypub.HostMeta)
	app.GET(defaultassets.Prefix+":name", defaultassets.Handler)
	app.GET("/.well-known/nodeinfo", activitypub.NodeInfo)
	app.GET("/nodeinfo/2.0", activitypub.NodeInfo20)
	app.GET("/nodeinfo/2.1", activitypub.NodeInfo21)
	activitypub.NodeInfoMatrixEnabled = homeserver.IsEnabled

	// ActivityPub Actor 端点
	app.GET("/users/:username", activitypub.ActorProfile)
	app.GET("/actor", activitypub.ActorProfile)
	app.GET("/actor/outbox", activitypub.Outbox)
	app.GET("/actor/followers", activitypub.Followers)
	app.GET("/actor/following", activitypub.Following)
	app.GET("/actor/collections/featured", activitypub.Featured)
	app.GET("/users/:username/statuses/:id", activitypub.StatusObject)
	app.GET("/users/:username/statuses/:id/activity", activitypub.LocalStatusActivity)
	app.GET("/users/:username/activities/:id", activitypub.OutboxActivity)
	app.GET("/ap/users/:username/activities/:id", activitypub.OutboxActivity)
	app.GET("/notes/:id", activitypub.ImportedStatusObject)
	app.GET("/notes/:id/activity", activitypub.ImportedStatusActivity)
	app.GET("/ap/statuses/:id", activitypub.ImportedStatusObject)
	app.GET("/ap/users/:username", activitypub.ActorProfile)
	app.GET("/ap/users/:username/outbox", activitypub.Outbox)
	app.GET("/ap/users/:username/followers", activitypub.Followers)
	app.GET("/ap/users/:username/following", activitypub.Following)
	app.GET("/ap/users/:username/collections/featured", activitypub.Featured)

	// 用户 Inbox（限流：每 IP 每分钟 50 次请求）
	userInboxGroup := app.Group("", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/users/inbox", 50))
	userInboxGroup.POST("/users/:username/inbox", activitypub.Inbox)
	userInboxGroup.POST("/ap/users/:username/inbox", activitypub.Inbox)
	userInboxGroup.POST("/actor/inbox", activitypub.Inbox)

	app.GET("/users/:username/outbox", activitypub.Outbox)
	app.GET("/users/:username/followers", activitypub.Followers)
	app.GET("/users/:username/following", activitypub.Following)
	app.GET("/users/:username/collections/featured", activitypub.Featured)

	// Shared Inbox（限流：每 IP 每分钟 100 次请求）
	inboxGroup := app.Group("", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/inbox", 100))
	inboxGroup.POST("/inbox", activitypub.SharedInbox)

	// ===== 账户注册与登录（自定义扩展，公开接口）=====
	v1ApiGroup.POST("/accounts/register", account.Register)
	v1ApiGroup.GET("/accounts/verify_email", account.VerifyEmail)
	v1ApiGroup.GET("/accounts/email/confirm", account.ConfirmEmailChange)
	v1ApiGroup.POST("/accounts/login", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v1/accounts/login", 30), account.Login)
	v1ApiGroup.POST("/accounts/login/two_factor", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v1/accounts/login/two_factor", 30), account.LoginTwoFactor)
	v1ApiGroup.POST("/accounts/session/refresh", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v1/accounts/session/refresh", 60), account.RefreshPersistentSession)
	v1ApiGroup.POST("/accounts/persistent/revoke", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v1/accounts/persistent/revoke", 60), account.RevokePersistentSession)
	v1ApiGroup.POST("/accounts/reset_password", account.RecoverPasswordVerifyEmail)
	v1ApiGroup.POST("/accounts/reset_password/verify_token", account.RecoverPassword)

	// Streaming 健康检查（公开）
	v1ApiGroup.GET("/streaming/health", streaming.Health)

	// ===== 可登录也可不登录的路由（v1）=====
	// AuthMiddleware 在无 token 时放行，由各 handler 决定是否需要登录。
	maybeAuthGroupV1 := v1ApiGroup.Group("", middleware.AuthMiddleware(), UGCVisitorGuard())
	readAccounts := middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadAccounts}
	readStatuses := middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses}
	readFollows := middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadFollows}
	readBlocks := middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadBlocks}
	writeFollows := middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteFollows}
	publicAccounts := maybeAuthGroupV1.Group("", middleware.CheckScopeIfTokenMiddleware(readAccounts))
	publicAccounts.GET("/accounts/search", account.Search)
	publicAccounts.GET("/accounts/lookup", account.Lookup)
	publicAccounts.GET("/accounts/:id", account.GetAccount)
	publicAccounts.GET("/accounts/:id/followers", account.Followers)
	publicAccounts.GET("/accounts/:id/following", account.Following)
	maybeAuthGroupV1.GET("/accounts/:id/statuses", middleware.CheckScopeIfTokenMiddleware(readStatuses), account.AccountStatuses)
	maybeAuthGroupV1.GET("/statuses/:id", status.Show)
	maybeAuthGroupV1.GET("/statuses/:id/context", status.Context)
	maybeAuthGroupV1.GET("/statuses/:id/card", status.Card)
	maybeAuthGroupV1.GET("/statuses/:id/reactions", status.Reactions)
	// Mastodon: GET /polls/:id is public (authorize_if_got_token!); a token
	// still needs read:statuses. Hidden polls answer 404 in the handler.
	maybeAuthGroupV1.GET("/polls/:id", middleware.CheckScopeIfTokenMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses}), status.ViewPoll)
	maybeAuthGroupV1.GET("/timelines/public", timelines.Public)
	maybeAuthGroupV1.GET("/timelines/list/:id", timelines.List)
	maybeAuthGroupV1.GET("/timelines/tag/:tag", timelines.Tag)
	maybeAuthGroupV1.GET("/bookmark_folders/:id", favourite.GetBookmarkFolder)
	maybeAuthGroupV1.GET("/bookmark_folders/:id/statuses", favourite.BookmarkFolderStatuses)
	maybeAuthGroupV1.GET("/streaming", streaming.Streaming)
	maybeAuthGroupV1.GET("/streaming/list", streaming.ListStreaming)
	maybeAuthGroupV1.GET("/streaming/hashtag/local", streaming.HashtagStreamingLocal)
	maybeAuthGroupV1.GET("/streaming/hashtag/remote", streaming.HashtagStreamingRemote)
	maybeAuthGroupV1.GET("/streaming/hashtag", streaming.HashtagStreamingAll)
	maybeAuthGroupV1.GET("/streaming/public/local", streaming.PublicStreamingLocal)
	maybeAuthGroupV1.GET("/streaming/public/remote", streaming.PublicStreamingRemote)
	maybeAuthGroupV1.GET("/streaming/public", streaming.PublicStreamingAll)
	maybeAuthGroupV1.GET("/tags/:id", account.GetTag)
	maybeAuthGroupV1.GET("/directory", account.GetDirectory)
	maybeAuthGroupV1.GET("/explore/groups", homeserver.HandleExploreGroups)
	maybeAuthGroupV1.GET("/explore/groups/:id/avatar", homeserver.HandleExploreGroupAvatar)
	maybeAuthGroupV1.GET("/custom_emojis", account.GetCustomEmojis)
	maybeAuthGroupV1.GET("/accounts/:id/featured_tags", account.AccountFeaturedTags)
	maybeAuthGroupV1.GET("/instance/peers", instance.Peers)
	maybeAuthGroupV1.GET("/instance/activity", instance.Activity)

	// 状态翻译（公开/可选认证）
	translateLimit := middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v1/statuses/:id/translate", 20)
	maybeAuthGroupV1.POST("/statuses/:id/translate", translateLimit, status.Translate)
	maybeAuthGroupV1.POST("/statuses/:id/translate/:lang", translateLimit, status.Translate)
	maybeAuthGroupV1.GET("/instance/translation_languages", status.TranslationLanguages)

	// 邀请码查询（公开）
	v1ApiGroup.GET("/invites/:code", account.GetInvite)

	// 标签关注/取关（需要登录）
	authTagGroup := v1ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware(), middleware.CheckScopeMiddleware(writeFollows))
	authTagGroup.POST("/tags/:id/follow", account.FollowTag)
	authTagGroup.POST("/tags/:id/unfollow", account.UnfollowTag)

	// 热门话题（公开）
	maybeAuthGroupV1.GET("/trends/tags", trends.ListTags)
	maybeAuthGroupV1.GET("/trends/statuses", trends.ListStatuses)
	maybeAuthGroupV1.GET("/trends/links", trends.ListLinks)

	// 公告（公开）
	maybeAuthGroupV1.GET("/announcements", account.ListAnnouncements)

	// ===== 需要登录的路由（v1）=====
	// 认证基础组：AuthMiddleware 解析 token，CheckAuthMiddleware 强制要求已登录。
	authGroupV1 := v1ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware())
	registerChatRoutes(authGroupV1)
	registerConnectionsRoutes(authGroupV1)
	registerDiscoveryRoutes(maybeAuthGroupV1, authGroupV1)
	registerAdminManagementRoutes(v1ApiGroup, authGroupV1)
	transfers := authGroupV1.Group("", transferapi.AuthorizeTransfer)
	for _, scope := range []string{"personal", "site"} {
		path := "/data/imports"
		if scope == "site" {
			path = "/admin/data/imports"
		}
		transfers.GET(path, transferapi.List(scope))
		transfers.POST(path, transferapi.Create(scope))
		transfers.GET(path+"/:id", transferapi.Get(scope))
		transfers.POST(path+"/:id/execute", transferapi.Execute(scope))
		transfers.GET(path+"/:id/report", transferapi.Report(scope))
		transfers.DELETE(path+"/:id", transferapi.Delete(scope))
	}
	transfers.GET("/data/export", transferapi.Export)
	transfers.GET("/data/archive", transferapi.ArchivedPosts)
	transfers.GET("/data/archive/:id", transferapi.ArchivedPost)

	// OAuth 应用凭证验证
	authGroupV1.GET("/oauth/authorized_applications", oauth.ListAuthorized)
	authGroupV1.DELETE("/oauth/authorized_applications/:id", oauth.RevokeAuthorized)
	authGroupV1.POST("/auth/passkey/register/begin", passkeyapi.RegisterBegin)
	authGroupV1.POST("/auth/passkey/register/finish", passkeyapi.RegisterFinish)
	authGroupV1.GET("/auth/passkeys", passkeyapi.List)
	authGroupV1.DELETE("/auth/passkeys/:id", passkeyapi.Delete)

	// 账户凭证
	authGroupV1.GET("/accounts/verify_credentials", middleware.CheckProfileScopeMiddleware(), account.VerifyCredentials)
	authGroupV1.GET("/accounts/relationships", middleware.CheckScopeMiddleware(readFollows), account.Relationships)
	authGroupV1.PATCH("/accounts/update_credentials", account.UpdateCredentials)
	authGroupV1.GET("/accounts/familiar_followers", middleware.CheckScopeMiddleware(readFollows), account.FamiliarFollowers)

	// 邀请码管理（已登录）
	authGroupV1.GET("/invites", account.ListInvites)
	authGroupV1.POST("/invites", account.CreateInvite)

	// 邮箱确认
	authGroupV1.POST("/emails/confirmations", account.SendEmailConfirmation)
	authGroupV1.POST("/emails/confirmations/verify", account.VerifyEmailConfirmation)

	// 账户操作 (block/unblock/mute/unmute/pin/unpin)
	authGroupV1.POST("/accounts/:id/block", account.Block)
	authGroupV1.POST("/accounts/:id/unblock", account.Unblock)
	authGroupV1.POST("/accounts/:id/mute", account.Mute)
	authGroupV1.POST("/accounts/:id/unmute", account.Unmute)
	authGroupV1.POST("/accounts/:id/pin", account.PinAccount)
	authGroupV1.POST("/accounts/:id/unpin", account.UnpinAccount)

	// 内部接口（仅允许 Web 端登录的 token，拒绝 OAuth token）
	authInternalGroupV1 := authGroupV1.Group("", middleware.InternalApiMiddleware())
	authInternalGroupV1.GET("/accounts/lifecycle", account.Lifecycle)
	lifecycle := authInternalGroupV1.Group("/accounts/lifecycle", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v1/accounts/lifecycle", 6))
	lifecycle.PUT("/aliases", account.UpdateAliases)
	lifecycle.POST("/move", account.MoveAccount)
	lifecycle.POST("/delete", account.RequestAccountDeletion)
	twoFactor := authInternalGroupV1.Group("/accounts/two_factor", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v1/accounts/two_factor", 30))
	twoFactor.GET("", account.TwoFactorStatus)
	twoFactor.POST("/setup", account.TwoFactorSetup)
	twoFactor.POST("/confirm", account.TwoFactorConfirm)
	twoFactor.POST("/backup_codes", account.TwoFactorRegenerateBackupCodes)
	twoFactor.POST("/disable", account.TwoFactorDisable)
	twoFactor.POST("/security_pin", account.TwoFactorSetSecurityPIN)
	twoFactor.POST("/security_pin/remove", account.TwoFactorRemoveSecurityPIN)
	// Logout revokes the caller's own token, so any valid token (web or OAuth) may use it.
	authGroupV1.GET("/accounts/logout", account.Logout)
	authGroupV1.POST("/accounts/logout", account.Logout)
	authInternalGroupV1.PUT("/accounts/me", account.UpdateAccount)
	authInternalGroupV1.PUT("/accounts/me/password", account.ChangePassword)
	authInternalGroupV1.POST("/accounts/me/email", account.RequestEmailChange)

	// 通知（读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadNotifications})).
		GET("/notifications", timelines.NotificationTimeline).
		GET("/notifications/:id", timelines.GetNotification).
		GET("/unread_counts", conversation.UnreadCounts)

	// 通知策略（读取）——与通知读取相同的 scope
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadNotifications})).
		GET("/notifications/policy", timelines.GetNotificationPolicy)

	// 通知（写入）——需要通知写入 scope
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteNotifications})).
		POST("/notifications/:id/dismiss", timelines.DismissNotification).
		POST("/notifications/clear", timelines.ClearNotifications).
		POST("/notifications/policy", timelines.UpdateNotificationPolicy)

	// 关注操作（写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(writeFollows)).
		POST("/accounts/:id/follow", account.Follow).
		DELETE("/accounts/:id/follow", account.UnFollow).
		POST("/accounts/:id/unfollow", account.UnFollow). // Mastodon API
		POST("/follow_requests/:id/authorize", follow_request.Authorize).
		POST("/follow_requests/:id/reject", follow_request.Reject)

	// 关注请求 / 屏蔽 / 静音 / 认可 / 已关注标签（读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(readFollows)).
		GET("/follow_requests", follow_request.List).
		GET("/hidden_reblogs", account.HiddenReblogsList).
		GET("/followed_tags", account.ListFollowedTags)
	authGroupV1.GET("/mutes", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadMutes}), account.MutesList)
	authGroupV1.GET("/endorsements", middleware.CheckScopeMiddleware(readAccounts), account.ListEndorsements)

	// 域名屏蔽（写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteBlocks})).
		POST("/domain_blocks", account.BlockDomain).
		DELETE("/domain_blocks", account.UnblockDomain)

	// 域名屏蔽（读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(readBlocks)).
		GET("/blocks", account.BlocksList).
		GET("/domain_blocks", account.DomainBlocksList)

	// 列表（写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteLists})).
		POST("/lists", list.CreateList).
		PUT("/lists/:id", list.UpdateList).
		DELETE("/lists/:id", list.DeleteList).
		POST("/lists/:id/followers", list.FollowList).
		DELETE("/lists/:id/followers", list.UnfollowList).
		POST("/lists/:id/accounts", list.AddAccountToList).
		DELETE("/lists/:id/accounts", list.RemoveAccountFromList).
		POST("/lists/:id/tags", list.AddListTags).
		DELETE("/lists/:id/tags", list.RemoveListTags)

	// 列表（读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadLists})).
		GET("/lists", list.GetMyLists).
		GET("/lists/:id", list.GetList).
		GET("/lists/:id/accounts", list.GetListAccounts).
		GET("/lists/:id/followers", list.GetListFollowers).
		GET("/lists/:id/tags", list.GetListTags).
		GET("/accounts/:id/lists", list.ListsContainingAccount)

	// 状态（写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteStatuses})).
		POST("/statuses", status.Create).
		DELETE("/statuses/:id", status.Delete).
		PUT("/statuses/:id", status.Update).
		POST("/statuses/:id/replace", status.Replace).
		POST("/statuses/:id/pin", status.Pin).
		POST("/statuses/:id/unpin", status.UnPin).
		POST("/statuses/:id/pin_reply", status.PinReply).
		DELETE("/statuses/:id/pin_reply", status.UnpinReply).
		POST("/statuses/:id/reblog", status.Reblog).
		POST("/statuses/:id/unreblog", status.Unreblog).
		PUT("/statuses/:id/reactions/:name", status.AddReaction).
		DELETE("/statuses/:id/reactions/:name", status.RemoveReaction).
		POST("/statuses/:id/mute", status.MuteStatus).
		POST("/statuses/:id/unmute", status.UnmuteStatus).
		POST("/polls/:id/votes", status.VotePoll).
		POST("/scheduled_statuses/:id", status.UpdateStatusScheduledAt).
		POST("/markers", marker.Save)

	// Favourites and bookmarks use their own Mastodon scopes.
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteFavourites})).
		POST("/statuses/:id/favourite", status.Favourite).
		POST("/statuses/:id/unfavourite", status.Unfavourite)
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteBookmarks})).
		POST("/statuses/:id/bookmark", status.Bookmark).
		POST("/statuses/:id/unbookmark", status.Unbookmark).
		POST("/bookmark_folders", favourite.CreateBookmarkFolder).
		PUT("/bookmark_folders/:id", favourite.UpdateBookmarkFolder).
		DELETE("/bookmark_folders/:id", favourite.DeleteBookmarkFolder).
		POST("/bookmark_folders/:id/statuses", favourite.AddStatusToBookmarkFolder).
		DELETE("/bookmark_folders/:id/statuses/:status_id", favourite.RemoveStatusFromBookmarkFolder)

	// 媒体上传（写入，需登录 + 媒体写入 scope + 限流：每用户每分钟 30 次）
	mediaGroup := v1ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware(),
		middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/media", 30))
	mediaGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteMedia})).
		POST("/media", media.Upload).
		POST("/media/v2", media.UploadAsync).
		GET("/media/:id/processing", media.GetProcessing).
		GET("/media/:id", media.Get).
		PUT("/media/:id", media.Update).
		DELETE("/media/:id", media.Delete)

	// Mastodon clients upload via POST /api/v2/media (async upload).
	v2ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware(),
		middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/media", 30),
		middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteMedia})).
		POST("/media", media.UploadAsync)

	// 状态（读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses})).
		GET("/statuses/:id/source", status.GetSource).
		GET("/statuses/:id/history", status.GetHistory).
		GET("/statuses/:id/favourited_by", status.FavouritedBy).
		GET("/statuses/:id/reblogged_by", status.RebloggedBy).
		GET("/scheduled_statuses/:id", status.ViewSingleScheduledStatus).
		GET("/scheduled_statuses", status.ListScheduledStatuses).
		GET("/timelines/home", timelines.Home).
		GET("/streaming/feed", streaming.FeedStreaming).
		GET("/timelines/mention", timelines.Mention).
		GET("/favourites", favourite.Favourites).
		GET("/bookmarks", favourite.Bookmarks).
		GET("/bookmark_folders", favourite.ListBookmarkFolders).
		GET("/history", historyapi.List).
		GET("/history/settings", historyapi.GetSettings)

	// 跨设备浏览历史写入
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteStatuses})).
		POST("/history", historyapi.Record).
		DELETE("/history", historyapi.Clear).
		DELETE("/history/:status_id", historyapi.Remove).
		PUT("/history/settings", historyapi.UpdateSettings)

	// 流式接口（需要读取状态 + 读取通知 scope）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses},
		middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadNotifications})).
		GET("/streaming/user", streaming.UserStreaming).
		GET("/streaming/direct", streaming.DirectStreaming).
		GET("/streaming/notifications", streaming.NotificationStreaming)

	// 会话 / 标记 / 偏好设置（读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses})).
		GET("/conversations", conversation.List).
		GET("/markers", marker.List)
	authGroupV1.GET("/preferences", middleware.CheckScopeMiddleware(readAccounts), account.GetPreferences)
	authGroupV1.PATCH("/preferences", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteAccounts}), account.UpdatePreferences)

	// 建议与公告（已登录）
	authGroupV1.GET("/suggestions", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadAccounts}), account.ListSuggestionsV1)
	authGroupV1.DELETE("/suggestions/:account_id", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteAccounts}), account.RemoveSuggestion)
	authGroupV1.POST("/announcements/:id/dismiss", account.DismissAnnouncement)
	authGroupV1.PUT("/announcements/:id/reactions/:name", account.AddAnnouncementReaction)
	authGroupV1.DELETE("/announcements/:id/reactions/:name", account.RemoveAnnouncementReaction)

	// 精选标签
	authGroupV1.GET("/featured_tags", middleware.CheckScopeMiddleware(readAccounts), account.ListFeaturedTags)
	authGroupV1.POST("/featured_tags", account.CreateFeaturedTag)
	authGroupV1.DELETE("/featured_tags/:id", account.DeleteFeaturedTag)
	authGroupV1.GET("/featured_tags/suggestions", middleware.CheckScopeMiddleware(readAccounts), account.SuggestFeaturedTags)

	// 推送通知订阅
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeOther, Value: models.AppScopePush})).
		POST("/push/subscription", account.CreatePushSubscription).
		GET("/push/subscription", account.GetPushSubscription).
		PUT("/push/subscription", account.UpdatePushSubscription).
		DELETE("/push/subscription", account.DeletePushSubscription)

	// 会话（写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteConversations})).
		DELETE("/conversations/:id", conversation.Remove).
		POST("/conversations/:id/read", conversation.MarkRead)

	// 过滤器（读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadFilters})).
		GET("/filters", filter.LegacyList).
		GET("/filters/:id", filter.LegacyShow).
		GET("/filters/:id/keywords", filter.KeywordsList).
		GET("/filters/keywords/:id", filter.KeywordView)

	// 过滤器（写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteFilters})).
		POST("/filters", filter.LegacyCreate).
		PUT("/filters/:id", filter.LegacyUpdate).
		DELETE("/filters/:id", filter.LegacyDelete).
		POST("/filters/:filter_id/keywords", filter.KeywordCreate).
		PUT("/filters/keywords/:id", filter.KeywordUpdate).
		DELETE("/filters/keywords/:id", filter.KeywordDelete)

	// 举报（写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteReports})).
		POST("/reports", report2.Create)
	registerAppealRoutes(authGroupV1)

	// ===== 管理员接口（v1）=====

	// 举报管理（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminReadReports})).
		GET("/admin/reports/", report2.List).
		GET("/admin/reports/:id", report2.GetReport)

	// 举报管理（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteReports})).
		PUT("/admin/reports/:id", report2.Update).
		DELETE("/admin/reports/:id", report2.Delete).
		POST("/admin/reports/:id/assign_to_self", report2.AssignToSelf).
		POST("/admin/reports/:id/unassign", report2.Unassign).
		POST("/admin/reports/:id/resolve", report2.Resolve).
		POST("/admin/reports/:id/reopen", report2.Reopen)

	// 规则管理（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteRules})).
		POST("/admin/rule", rule.Create).
		PUT("/admin/rule/:id", rule.Update).
		DELETE("/admin/rule/:id", rule.Delete)

	// 账户管理（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminReadAccounts})).
		GET("/admin/accounts", admin.ListAccounts).
		GET("/admin/accounts/:id", admin.GetAccount).
		GET("/admin/accounts/:id/two_factor", admin.GetAccountTwoFactor)

	// 账户管理（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteAccounts})).
		POST("/admin/accounts/:id/action", admin.PerformAccountAction).
		POST("/admin/accounts/:id/enable", admin.EnableAccount).
		POST("/admin/accounts/:id/approve", admin.ApproveAccount).
		POST("/admin/accounts/:id/reject", admin.RejectAccount).
		POST("/admin/accounts/:id/unsilence", admin.UnsilenceAccount).
		POST("/admin/accounts/:id/unsuspend", admin.UnsuspendAccount).
		POST("/admin/accounts/:id/two_factor/reset", admin.ResetAccountTwoFactor).
		DELETE("/admin/accounts/:id", admin.DeleteAccount)

	// 状态管理（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminRead})).
		GET("/admin/statuses/:id", admin.GetStatus)

	// 状态管理（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWrite})).
		POST("/admin/statuses/:id/action", admin.PerformStatusAction).
		DELETE("/admin/statuses/:id", admin.DeleteStatus)

	// 统计（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminRead})).
		GET("/admin/dimensions", admin.GetDimensions).
		GET("/admin/measures", admin.GetMeasures).
		GET("/admin/retention", admin.GetRetention)

	// 自定义表情管理（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminRead})).
		GET("/admin/custom_emojis", admin.ListCustomEmojis).
		GET("/admin/emoji_roles", admin.EmojiRoles).
		GET("/admin/custom_emojis/:id", admin.GetCustomEmoji)

	// 自定义表情管理（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWrite})).
		POST("/admin/custom_emojis", admin.CreateCustomEmoji).
		POST("/admin/custom_emojis/upload", admin.UploadCustomEmoji).
		POST("/admin/custom_emojis/batch", admin.BatchCustomEmojis).
		PUT("/admin/custom_emojis/:id", admin.UpdateCustomEmoji).
		DELETE("/admin/custom_emojis/:id", admin.DeleteCustomEmoji).
		POST("/admin/custom_emojis/:id/copy", admin.CopyCustomEmoji).
		POST("/admin/custom_emojis/:id/enable", admin.EnableCustomEmoji).
		POST("/admin/custom_emojis/:id/disable", admin.DisableCustomEmoji)

	// 中继管理（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminRead})).
		GET("/admin/relays", admin.ListRelays).
		GET("/admin/relays/inboxes", admin.GetRelayInboxes).
		GET("/admin/relays/:id", admin.GetRelay)

	// 中继管理（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWrite})).
		POST("/admin/relays", admin.CreateRelay).
		DELETE("/admin/relays/:id", admin.DeleteRelay).
		POST("/admin/relays/:id/enable", admin.EnableRelay).
		POST("/admin/relays/:id/disable", admin.DisableRelay)

	// ===== 群组 API（需要登录）=====
	groupsGroup := v1ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware())
	groupsGroup.POST("/groups", group2.CreateGroup)
	groupsGroup.GET("/groups", group2.GetMyGroups)
	groupsGroup.GET("/groups/:id", group2.GetGroup)
	groupsGroup.DELETE("/groups/:id", group2.DeleteGroup)
	groupsGroup.POST("/groups/:id/invite", group2.InviteMember)
	groupsGroup.DELETE("/groups/:id/members/:member_id", group2.RemoveMember)
	groupsGroup.GET("/groups/:id/messages", group2.GetGroupMessages)
	groupsGroup.POST("/groups/:id/messages", group2.SendGroupMessage)
	groupsGroup.POST("/groups/:id/bridge", group2.BridgeGroup)

	// ===== 联系人 API（需要登录）=====
	contactsGroup := v1ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware())
	contactsGroup.POST("/contacts", contact.AddContact)
	contactsGroup.GET("/contacts", contact.GetContacts)
	contactsGroup.DELETE("/contacts/:id", contact.RemoveContact)
	contactsGroup.POST("/contacts/:id/block", contact.BlockContact)
	// 注意：静态路径 /contacts/requests 与 /contacts/lookup 须避免与参数路由冲突；
	// 此处仅有 DELETE /contacts/:id（HTTP 方法不同），故无冲突。
	contactsGroup.GET("/contacts/requests", contact.GetPendingRequests)
	contactsGroup.POST("/contacts/requests/:id/accept", contact.AcceptRequest)
	contactsGroup.POST("/contacts/requests/:id/reject", contact.RejectRequest)
	contactsGroup.GET("/contacts/lookup/matrix/:account_id", contact.LookupMatrixUser)
	contactsGroup.GET("/contacts/lookup/local", contact.SearchLocalUser)

	// ===== 向后兼容：v2 接口（deprecated）=====
	v2ApiGroup.POST("/accounts/register", account.Register)
	v2ApiGroup.GET("/accounts/verify_email", account.VerifyEmail)
	v2ApiGroup.GET("/accounts/email/confirm", account.ConfirmEmailChange)
	v2ApiGroup.POST("/accounts/login", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v2/accounts/login", 30), account.Login)
	v2ApiGroup.POST("/accounts/login/two_factor", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v2/accounts/login/two_factor", 30), account.LoginTwoFactor)
	v2ApiGroup.POST("/accounts/session/refresh", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v2/accounts/session/refresh", 60), account.RefreshPersistentSession)
	v2ApiGroup.POST("/accounts/persistent/revoke", middleware.APIRateLimitMiddleware(middleware.GetRedisClient(), "/api/v2/accounts/persistent/revoke", 60), account.RevokePersistentSession)
	v2ApiGroup.POST("/accounts/reset_password", account.RecoverPasswordVerifyEmail)
	v2ApiGroup.POST("/accounts/reset_password/verify_token", account.RecoverPassword)
	v2ApiGroup.GET("/streaming/health", streaming.Health)

	// Search API v2（Mastodon 标准搜索端点，可选认证）
	v2ApiGroup.Group("", middleware.AuthMiddleware(), UGCVisitorGuard()).GET("/search", search.Search)

	// Suggestions API v2（需要登录）
	v2ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware(), middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadAccounts})).GET("/suggestions", account.ListSuggestions)

	// 可登录也可不登录的路由（v2 兼容）
	maybeAuthGroup := v2ApiGroup.Group("", middleware.AuthMiddleware(), UGCVisitorGuard())
	publicAccountsV2 := maybeAuthGroup.Group("", middleware.CheckScopeIfTokenMiddleware(readAccounts))
	publicAccountsV2.GET("/accounts/search", account.Search)
	publicAccountsV2.GET("/accounts/:id", account.GetAccount)
	publicAccountsV2.GET("/accounts/:id/followers", account.Followers)
	publicAccountsV2.GET("/accounts/:id/following", account.Following)
	maybeAuthGroup.GET("/accounts/:id/statuses", middleware.CheckScopeIfTokenMiddleware(readStatuses), account.AccountStatuses)
	maybeAuthGroup.GET("/statuses/:id", status.Show)
	maybeAuthGroup.GET("/statuses/:id/context", status.Context)
	maybeAuthGroup.GET("/polls/:id", middleware.CheckScopeIfTokenMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses}), status.ViewPoll)
	maybeAuthGroup.GET("/timelines/public", timelines.Public)
	maybeAuthGroup.GET("/timelines/list/:id", timelines.List)
	maybeAuthGroup.GET("/timelines/tag/:tag", timelines.Tag)
	maybeAuthGroup.GET("/streaming/list", streaming.ListStreaming)
	maybeAuthGroup.GET("/streaming/hashtag/local", streaming.HashtagStreamingLocal)
	maybeAuthGroup.GET("/streaming/hashtag/remote", streaming.HashtagStreamingRemote)
	maybeAuthGroup.GET("/streaming/hashtag", streaming.HashtagStreamingAll)
	maybeAuthGroup.GET("/streaming/public/local", streaming.PublicStreamingLocal)
	maybeAuthGroup.GET("/streaming/public/remote", streaming.PublicStreamingRemote)
	maybeAuthGroup.GET("/streaming/public", streaming.PublicStreamingAll)

	// 需要登录的路由（v2 兼容）
	authGroup := v2ApiGroup.Group("", middleware.AuthMiddleware(), middleware.CheckAuthMiddleware())

	// 内部接口（仅 Web 端 token）
	authInternalGroup := authGroup.Group("", middleware.InternalApiMiddleware())
	authGroup.GET("/accounts/logout", account.Logout)
	authGroup.POST("/accounts/logout", account.Logout)
	authInternalGroup.PUT("/accounts/me", account.UpdateAccount)
	authInternalGroup.PUT("/accounts/me/password", account.ChangePassword)
	authInternalGroup.POST("/accounts/me/email", account.RequestEmailChange)

	// 通知（读取）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadNotifications})).
		GET("/notifications", timelines.GroupedNotificationTimeline).
		GET("/notifications/unread_count", conversation.UnreadNotificationCount)

	// 关注操作（写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteFollows})).
		POST("/accounts/:id/follow", account.Follow).
		DELETE("/accounts/:id/follow", account.UnFollow).
		POST("/accounts/:id/unfollow", account.UnFollow) // Mastodon API

	// 列表（写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteLists})).
		POST("/lists", list.CreateList).
		PUT("/lists/:id", list.UpdateList).
		DELETE("/lists/:id", list.DeleteList).
		POST("/lists/:id/followers", list.FollowList).
		DELETE("/lists/:id/followers", list.UnfollowList).
		POST("/lists/:id/accounts", list.AddAccountToList).
		DELETE("/lists/:id/accounts", list.RemoveAccountFromList).
		POST("/lists/:id/tags", list.AddListTags).
		DELETE("/lists/:id/tags", list.RemoveListTags)

	// 列表（读取）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadLists})).
		GET("/lists", list.GetMyLists).
		GET("/lists/:id", list.GetList).
		GET("/lists/:id/accounts", list.GetListAccounts).
		GET("/lists/:id/followers", list.GetListFollowers).
		GET("/lists/:id/tags", list.GetListTags).
		GET("/accounts/:id/lists", list.ListsContainingAccount)

	// 状态（写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteStatuses})).
		POST("/statuses", status.Create).
		DELETE("/statuses/:id", status.Delete).
		PUT("/statuses/:id", status.Update).
		POST("/statuses/:id/replace", status.Replace).
		POST("/statuses/:id/pin", status.Pin).
		POST("/statuses/:id/unpin", status.UnPin).
		POST("/statuses/:id/reblog", status.Reblog).
		POST("/statuses/:id/unreblog", status.Unreblog).
		POST("/statuses/:id/favourite", status.Favourite).
		POST("/statuses/:id/unfavourite", status.Unfavourite).
		POST("/statuses/:id/mute", status.MuteStatus).
		POST("/statuses/:id/unmute", status.UnmuteStatus).
		POST("/statuses/:id/bookmark", status.Bookmark).
		POST("/statuses/:id/unbookmark", status.Unbookmark).
		POST("/polls/:id/votes", status.VotePoll).
		POST("/scheduled_statuses/:id", status.UpdateStatusScheduledAt).
		POST("/markers", marker.Save)

	// 状态（读取）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses})).
		GET("/statuses/:id/source", status.GetSource).
		GET("/statuses/:id/history", status.GetHistory).
		GET("/statuses/:id/favourited_by", status.FavouritedBy).
		GET("/statuses/:id/reblogged_by", status.RebloggedBy).
		GET("/scheduled_statuses/:id", status.ViewSingleScheduledStatus).
		GET("/scheduled_statuses", status.ListScheduledStatuses).
		GET("/timelines/home", timelines.Home).
		GET("/timelines/mention", timelines.Mention)

	// 流式接口（读取状态 + 读取通知）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses},
		middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadNotifications})).
		GET("/streaming/user", streaming.UserStreaming).
		GET("/streaming/direct", streaming.DirectStreaming).
		GET("/streaming/notifications", streaming.NotificationStreaming)

	// 会话 / 标记（读取）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadStatuses})).
		GET("/conversations", conversation.List).
		GET("/markers", marker.List)

	// 会话（写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteConversations})).
		DELETE("/conversations/:id", conversation.Remove).
		POST("/conversations/:id/read", conversation.MarkRead)

	// 过滤器（读取）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeRead, Value: models.AppScopeReadFilters})).
		GET("/filters", filter.List).
		GET("/filters/:id", filter.Show).
		GET("/filters/:id/keywords", filter.KeywordsList).
		GET("/filters/keywords/:id", filter.KeywordView)

	// 过滤器（写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteFilters})).
		POST("/filters", filter.Create).
		PUT("/filters/:id", filter.Update).
		DELETE("/filters/:id", filter.Delete).
		POST("/filters/:filter_id/keywords", filter.KeywordCreate).
		PUT("/filters/keywords/:id", filter.KeywordUpdate).
		DELETE("/filters/keywords/:id", filter.KeywordDelete)

	// 举报（写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeWrite, Value: models.AppScopeWriteReports})).
		POST("/reports", report2.Create)
	registerAppealRoutes(authGroup)

	// 举报管理（管理员读取）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminReadReports})).
		GET("/admin/reports/", report2.List).
		GET("/admin/reports/:id", report2.GetReport)

	// 举报管理（管理员写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteReports})).
		PUT("/admin/reports/:id", report2.Update).
		DELETE("/admin/reports/:id", report2.Delete).
		POST("/admin/reports/:id/assign_to_self", report2.AssignToSelf).
		POST("/admin/reports/:id/unassign", report2.Unassign).
		POST("/admin/reports/:id/resolve", report2.Resolve).
		POST("/admin/reports/:id/reopen", report2.Reopen)

	// 规则管理（管理员写入）
	authGroup.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteRules})).
		POST("/admin/rule", rule.Create).
		PUT("/admin/rule/:id", rule.Update).
		DELETE("/admin/rule/:id", rule.Delete)

	// ===== Matrix Bridge 端点 =====
	// Matrix AS Webhook 端点（供 Homeserver 调用，内部通过 HS Token 鉴权）
	matrixWebhookHandler := matrix.NewWebhookHandler(nil)
	app.PUT("/_matrix/app/v1/transactions/:txnId", matrixWebhookHandler.HandleTransaction)
	// Note: GET /users/:userId 和 /rooms/:roomAlias 由 RegisterAppServiceRoutes 注册
	app.GET("/_matrix/health", matrixWebhookHandler.HandleHealthCheck)

	// ===== Matrix Homeserver 端点（Client-Server & Server-Server API）=====
	// 注册完整的 Matrix Client-Server API v1.17
	homeserver.RegisterRoutes(app)
	// 注册 Matrix Federation API v1.17
	homeserver.RegisterFederationRoutes(app)
	// 注册额外的联邦路由（Backfill 等）
	homeserver.RegisterBackfillRoutes(app)
	homeserver.RegisterAdditionalFederationRoutes(app)
	// 注册联邦 E2EE 路由（密钥查询、认领、To-Device 消息）
	homeserver.RegisterFederationE2EERoutes(app)
	// 注册关系 API（回复、反应、编辑、线程）
	safeRegisterRoutes(func() { homeserver.RegisterRelationsRoutes(app) })
	// 注册推送 API（Push Gateway）
	safeRegisterRoutes(func() { homeserver.RegisterPushRoutes(app) })
	// 注册 Spaces API
	safeRegisterRoutes(func() { homeserver.RegisterSpacesRoutes(app) })
	// 注册应用服务 API
	safeRegisterRoutes(func() { homeserver.RegisterAppServiceRoutes(app) })
	// 注册房间升级 API
	safeRegisterRoutes(func() { homeserver.RegisterRoomUpgradeRoutes(app) })
	// 注册密钥共享 API
	safeRegisterRoutes(func() { homeserver.RegisterKeySharingRoutes(app) })
	// 注册设备列表联邦 API
	safeRegisterRoutes(func() { homeserver.RegisterDeviceListRoutes(app) })
	// 注册批量发送 API (MSC2716)
	safeRegisterRoutes(func() { homeserver.RegisterBatchSendRoutes(app) })
	// 注册异步媒体 API (MSC2246)
	safeRegisterRoutes(func() { homeserver.RegisterAsyncMediaRoutes(app) })
	// 注册账户管理 API
	safeRegisterRoutes(func() { homeserver.RegisterAccountRoutes(app) })

	// ===== 矩阵管理 API（需要管理员权限）=====

	// 矩阵状态（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminRead})).
		GET("/admin/matrix/status", admin.GetMatrixStatus).
		GET("/admin/matrix/config", admin.GetMatrixConfig).
		GET("/admin/seo/sitemap", seo.AdminStatus)

	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWrite})).
		POST("/admin/seo/sitemap", seo.AdminRefresh)

	// 矩阵管理（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWrite})).
		POST("/admin/matrix/start", admin.StartMatrixBridge).
		POST("/admin/matrix/stop", admin.StopMatrixBridge).
		POST("/admin/matrix/migrate", admin.RunMatrixMigration).
		POST("/admin/matrix/test", admin.TestMatrixConnection)

	// ===== 缩略图管理 API（需要管理员权限）=====

	// 缩略图（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminReadThumbnails})).
		GET("/admin/thumbnails", admin.ListThumbnails).
		GET("/admin/thumbnails/:id", admin.GetThumbnail).
		GET("/admin/thumbnails/stats", admin.GetThumbnailStats).
		GET("/admin/thumbnails/config", admin.GetThumbnailConfig)

	// 缩略图（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteThumbnails})).
		PUT("/admin/thumbnails/config", admin.UpdateThumbnailConfig).
		DELETE("/admin/thumbnails/:id", admin.DeleteThumbnail).
		POST("/admin/thumbnails/:id/regenerate", admin.RegenerateThumbnail).
		POST("/admin/thumbnails/purge", admin.PurgeThumbnails)

	// ===== Captcha 管理 API（需要管理员权限）=====

	// Captcha 配置（管理员读取）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminRead})).
		GET("/admin/captcha/config", common.AdminGetCaptchaConfig)

	// Captcha 配置（管理员写入）
	authGroupV1.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWrite})).
		PUT("/admin/captcha/config", common.AdminUpdateCaptchaConfig)
}

// registerAppealRoutes lets a suspended account file one appeal, and lets
// moderators list and resolve those appeals. Login restoration stays on the
// existing account unsuspend action.
func registerAppealRoutes(auth *gin.RouterGroup) {
	auth.GET("/appeals", appealapi.List)
	auth.POST("/appeals", appealapi.Create)
	auth.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminReadReports})).
		GET("/admin/appeals", appealapi.AdminList)
	auth.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteReports})).
		POST("/admin/appeals/:id/resolve", appealapi.Resolve)
	auth.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminReadReports})).
		GET("/admin/new-account-reviews", appealapi.Reviews)
	auth.Group("", middleware.CheckScopeMiddleware(middleware.Scope{Type: models.AppScopeTypeAdmin, Value: models.AppScopeAdminWriteReports})).
		POST("/admin/new-account-reviews/:id", appealapi.Review)
}

// safeRegisterRoutes runs a route-group registration and fails fast if it
// panics (gin panics on duplicate or conflicting routes). Swallowing that
// panic used to silently drop the whole group, so log it and re-panic to stop
// startup on what is always a programming error.
func safeRegisterRoutes(fn func()) {
	defer func() {
		if p := recover(); p != nil {
			applog.Error(fmt.Sprintf("route registration failed: %v", p))
			panic(p)
		}
	}()

	fn()
}

// registerPublicFileRoutes serves public files. Each route also answers
// HEAD (link checkers, CDNs and crawlers probe with it); the handlers
// already omit the body for HEAD.
func registerPublicFileRoutes(app gin.IRoutes) {
	both := []string{http.MethodGet, http.MethodHead}
	app.Match(both, "/media/:id/*file", media.Serve)
	app.Match(both, "/emoji-assets/:file", emojiasset.Serve)
	app.Match(both, "/api/v1/avatars/default/:seed", defaultavatar.Serve)
	app.Match(both, "/card-images/:file", linkcard.ServeImage)
	app.Match(both, "/proxy/media/:token", mediaproxyserve.Serve)
	app.Match(both, "/system/*file", transferapi.ServeMediaAlias)
	app.Match(both, "/files/*file", transferapi.ServeMediaAlias)
}
