# archive.org 爬虫与 Wayback 回放支持设计

本文给出可直接落地的实现方案，使 Internet Archive 的 Heritrix 爬虫（`archive.org_bot` / `ia_archiver`）以及 Wayback Machine 的 “Save Page Now” 能够完整抓取并回放本站**本地公开账号**及其 **`public` / `unlisted` 帖子**。示例主机一律使用 `https://community.example` 与 `remote.example`。

核心目标是 **Wayback Machine 上的忠实长期保存**：即使本站日后离线，或某个账号后来被删除，人们仍能在存档里按当时访客可见的公开数据，完整浏览资料页、帖子和对话上下文。快照必须自包含、无 JS，并用标准 HTML 标签引用本地静态资源，以便 Heritrix 在同一次抓取中把 HTML 与二进制资源一并写入 WARC。

文中的路径、符号、行号、字段与路由均对照当前 `master` 工作树核对。实现时以源码为准；若后续提交改动了这些位置，先重新核对再改代码。

## 已锁定的产品决策

- **范围**：只收录本地公开用户。归档列表与 sitemap **不**列入远程镜像资料页，也**不**列入远程帖子。
- **帖子可见性**：`public` 与 `unlisted` 的本地帖子同时进入服务端渲染正文、归档分页列表和 sitemap。
- **隐私与排除**：严格排除 `private`（仅关注者）、`direct`、转发/boost（保持 `noindex`，不进 sitemap）、已删除帖、定时未发布帖、封禁账号、已申请删除的账号、`no_index` 账号、`require_signin_to_view` 账号。遵守 `moderation.ugc_visibility_for_visitor`：值为 `none` 时，不向访客暴露公开正文、归档页或含用户内容的 sitemap。

---

## 1. 背景与目标

### 1.1 为什么 Heritrix / Wayback 难以收录当前站点

当前网页是 Vue SPA。源码壳 `frontend/index.html` 的 `<body>` 只有空的 `<div id="app"></div>`（第 21 行）和 `<script type="module" src="/src/main.ts"></script>`（第 22 行）。生产构建会把该脚本换成带哈希的打包文件，并通常附带 `modulepreload`。`frontend/src/main.ts` 第 64 行执行 `app.mount('#app')`，挂载时会替换 `#app` 的子节点。

时间线正文由客户端请求 API 后渲染：

- `frontend/src/domains/timeline/presentation/components/TimelineFeed.vue` 用 `IntersectionObserver` 与 “加载更多” 按钮拉取后续页（第 69–80、177–178 行），帖子卡片本身不提供指向帖子详情的 `<a href>`。
- `frontend/src/shared/components/post/PostCard.vue` 的 `navigateToDetail`（第 130–136 行）和卡片点击（第 139–142、203 行）走 `router.push`。作者名通过 `AccountLink.vue` 的 `router-link` 生成 `<a :href>`（第 15–19 行），时间戳 `RelativeTime.vue` 只输出 `<time>`（第 27 行），没有帖子永久链接。

Heritrix 默认不执行 JavaScript。它看到的是空壳或仅有 `<head>` 元数据的 HTML，无法从时间线发现帖子 URL，也无法保存可读正文。Wayback 回放时浏览器会执行存档里的 `<script>`：若 SPA 包仍在，Vue 会清空 `#app`，再请求 `/api/v1/...`。存档站点通常无法提供这些 API，页面变成空白或报错。

服务端目前只改 `<head>`：

- `cmd/community/spa.go` 的 `spaFallback`（第 144–175 行）对 SPA 路由调用 `seo.Resolve`，再用 `seo.Inject` 写入 title / description / canonical，响应头为 `Cache-Control: no-store`（第 172–174 行）。
- `seo/meta.go` 的 `Inject`（第 42–62 行）只改 `<head>`，不写入 `<body>`。
- `frontend/src/shared/router/routes.ts` 已有公开路由 `/@:username`、`/@:username/status/:statusId`（别名 `/@:username/:statusId(\\d+)`）和 `/tags/:tag`（第 174–216 行）。这些路径目前仍返回空 `#app`。

### 1.2 目标

1. 访客可见的本地资料页、公开/不公开帖子页、标签页，在首次 HTML 响应中带有可读正文和可跟随的 `<a href>`。
2. 提供不依赖 JS、不依赖 sitemap 的 HTML 归档分页，使爬虫能走到每一位本地公开用户和每一条符合条件的帖子。
3. 将 `/sitemap.xml` 升级为分片 sitemap index，请求路径不再全表扫描。
4. 对识别为 archive.org 的请求，返回**无 JS 的自包含静态 HTML**，使 Wayback 回放时不会被 Vue 清空。快照须达到可独立阅读的完整度：资料页含头像、横幅、简介、字段、计数、置顶帖与归档分页；帖页含正文、表情、媒体、投票、链接卡片、引用、互动计数，以及访客可见的祖先与回复线程。
5. 本地头像、横幅、自定义表情、帖子媒体、链接卡片缩略图一律写成 `<img src>` / `<video src poster>` / `<a href>`，让 Heritrix 把这些二进制资源与 HTML 一起写入 WARC。
6. 普通浏览器与 Google/Bing 继续获得同一套 SPA 壳（可含渐进增强的 `#app` 正文），避免对搜索引擎做内容伪装。
7. 隐私门闩与现有 `seo.Resolve` 保持一致，并按上文锁定决策收紧收录范围。存档只保存抓取当时访客已经能看到的公开/不公开数据。

---

## 2. 当前实现与瓶颈分析

### 2.1 SPA 回退与 SEO 头

`cmd/community/main.go` 第 365 行把未匹配路由交给 `spaFallback`。`seo.Start` 在第 178 行启动 sitemap 后台任务。

`spaFallback`（`cmd/community/spa.go` 第 144–175 行）：

- `GET`/`HEAD` 且路径像前端路由时返回 `index.html`。
- `isSPARoute`（第 86–113 行）允许 `/`、`/@user`、`/@user/status/1`、`/tags/x` 等。
- `staticExtensions`（第 74–81 行）包含 `.xml` 与 `.txt`。未单独注册的 `/sitemaps/*.xml` 或误落到 `NoRoute` 的 `/robots.txt` 会得到 JSON 404，而不是 SPA 壳。
- 实体缺失时 `seo.Resolve` 返回 404，壳仍以 HTML 送出（第 172–174 行）。

`seo.Resolve`（`seo/resolve.go` 第 30–82 行）按路径分类。当前 `classify`（第 110–168 行）：

- `/tags/:name` 只接受两段路径（第 140–144 行）。`/tags/:tag/archive` 今天会落到 `routeNotFound`。
- `/@user` 的第二段只识别 `followers` / `following` 或数字 id（第 150–158 行）。`/@user/archive` 今天是 404。
- 非 `@` 开头的第一段，除已列出的保留字外一律 404（第 146–148 行）。`/archive/users` 今天是 404。

因此归档路由必须同时改 `classify`、注册专用 handler（或让 `spaFallback` 识别这些路径），并避免被 `staticExtensions` 误伤。

### 2.2 现有隐私门闩（实现必须复用）

`seo.Resolve` 注释（第 16–28 行）概括了当前规则：访客能打开的公开/不公开帖、本地账号和远程镜像可以索引；仅关注者、私信、转发、仅登录可见、`none` 登录墙、封禁/删除账号、暂停域名、账号自己的 noindex、登录后页面不进索引。缺失实体返回真实 HTTP 404。

关键函数：

| 符号 | 位置 | 行为 |
| --- | --- | --- |
| `profileIndexable` | `seo/resolve.go` 第 381–389 行 | 封禁、申请删除、`NoIndex`、`RequireSigninToView` 则不可索引；否则看 `guestCanSee` 或远程镜像开关 |
| `guestCanSee` | 第 402–408 行 | 调用 `moderation.Current().GuestCanSee(host)` |
| `GuestCanSee` | `moderation/settings.go` 第 273–281 行 | `none` 全否；`local` 仅 `host == ""`；`all` 为真 |
| `resolveStatus` | `seo/resolve.go` 第 438–489 行 | 查询要求 `deleted_at IS NULL AND scheduled_at IS NULL`；`private`/`direct` 返回 404；转发在原文不可用时 404 |
| `statusTextHidden` | 第 612–622 行 | 作者 `RequireSigninToView` 或 UGC=`none` 时隐藏正文 |
| `indexableVisibility` | 第 624–626 行 | 仅 `StatusVisibilityPublic` 与 `StatusVisibilityUnlisted` |
| `statusIndexable` | 第 628–647 行 | 隐藏正文、可见性不符、转发、作者 `NoIndex`/封禁/申请删除 → 不可索引 |
| `findAccount` | 第 676–699 行 | `AccountSuspended` 或 `DeletionRequestedAt != nil` 视为缺失，HTML 404 |
| `AccountSuspended` | `models/profile_availability.go` 第 45–72 行 | `accounts.is_ban`，或本地登录用户 `users.is_ban` |
| `resolveTag` | `seo/resolve.go` 第 277–299 行 | 隐藏标签或 UGC=`none` 时 `noindex` |

可见性常量在 `models/status.go` 第 31–36 行：`StatusVisibilityPublic`、`Unlisted`、`Private`、`Direct`。访客可读规则在 `Status.CanView`（第 842–846 行）：未登录只能看 `public` 与 `unlisted`，且定时帖不可见。`LocalOnly` 只拦截远程账号查看（第 839–840 行），本站访客仍可读本地 `local_only` 帖。

账号字段：`models/account.go` 第 22 行 `DeletionRequestedAt`，第 64 行 `NoIndex`（列 `no_index`），第 86 行 `RequireSigninToView`，第 93 行 `IsBan`，第 94 行 `DeletedAt`。`IsLocal()`（第 257–259 行）为 `Domain == nil`。

`moderation.ugc_visibility_for_visitor` 的键与取值在 `moderation/settings.go` 第 23、46–48 行：`all` / `local` / `none`。

API 侧访客守卫是 `UGCVisitorGuard`（`ugc_visibility.go` 第 53–108 行），挂在 `maybeAuthGroupV1`（`router.go` 第 202 行）。`none` 时用户内容 API 返回 401。HTML 归档页**不能**依赖前端再调这些 API；服务端渲染必须自己执行同一套门闩。

### 2.3 现有 sitemap 与 robots.txt

`seo/sitemap.go`：

- 上限 `defaultProfileLimit = 1000`、`defaultTagLimit = 1000`（第 21–24 行）。注释写明：单帖、`/notes/` 别名、远程资料镜像故意不进 sitemap（第 26–30 行）。
- 内存缓存 TTL 24 小时（第 34、56–76 行）。`Start` 在启动时重建，之后每天一次。
- `Serve` 处理 `GET /sitemap.xml`（第 120–130 行），`Cache-Control: public, max-age=300`。
- `build`（第 158–188 行）只写入首页、关于页，以及在 UGC 不是 `none` 时的本地资料页与标签页。
- `publicProfiles`（第 206–238 行）只统计 `visibility = public` 的本地原帖（第 218 行），**不含 `unlisted`**。过滤 `accounts.domain IS NULL`、`is_ban`、`no_index`、`require_signin_to_view`、`deletion_requested_at`，并排除 `users.is_ban`。
- `recentTags`（第 247–279 行）同样只认公开本地原帖，并跳过 `IsHiddenTag`。

`router.go` 第 140–142 行：`GET /robots.txt`、`GET` 与 `HEAD /sitemap.xml`。`HEAD /robots.txt` **没有**注册。`cmd/community/main.go` 第 250 行设置了 `HandleMethodNotAllowed = true`，因此今天的 `HEAD /robots.txt` 会得到 405。

`RobotsTxt`（`ugc_visibility.go` 第 322–330 行）对所有 UA 输出：

```
User-agent: *
Disallow: /admin
Disallow: /settings
Sitemap: https://community.example/sitemap.xml
```

UGC=`none` 时追加 `Disallow: /@` 与 `Disallow: /notes`。测试见 `ugc_visibility_test.go` 第 140–158 行。

现有测试 `TestSitemapListsHomeAboutProfilesAndTagsOnly`（`seo/seo_test.go` 第 148–212 行）断言 sitemap **不含** `/status/`。`TestNonPrivateGuestVisibleContentIsIndexable`（第 411–483 行）确认本地 `unlisted` 帖的 `<head>` 可索引。升级 sitemap 后必须改写这些断言，并补上 `unlisted` 帖 URL。

### 2.4 前端可爬取性

| 组件 | 现状 | 对爬虫的影响 |
| --- | --- | --- |
| `frontend/index.html` 第 21–22 行 | 空 `#app` + module 脚本 | 无 JS 时无正文 |
| `PostCard.vue` 第 130–142、203 行 | 点击卡片 `router.push` | 无帖子 `<a href>` |
| `AccountLink.vue` 第 15–19 行 | 有资料页 `<a href>` | 仅在 Vue 渲染后出现 |
| `RelativeTime.vue` 第 27 行 | 只有 `<time>` | 无永久链接 |
| `TimelineFeed.vue` 第 69–80、177–178 行 | 无限滚动 / 按钮加载 | 无 JS 时看不到后续页 |
| `routes.ts` 第 174–216 行 | 有资料/帖/标签路由 | 无 `/archive`、无 `/directory` 页面路由 |
| `main.ts` 第 64 行 | `app.mount('#app')` | 会替换服务端写入的 `#app` 子节点 |

`GET /api/v1/directory`（`router.go` 第 236 行，`controllers/api/account/directory.go` 第 23–32 行）只列出 `discoverable = true` 的账号，默认 40、最大 80。HTML 用户目录**不要**复用 `discoverable` 过滤：sitemap 与锁定决策按 `no_index` 等字段判断，`discoverable` 默认是 false（`models/account.go` 第 62 行）。

### 2.5 媒体 URL

本地附件由 `serializer.ToMediaAttachment` 生成稳定地址（`serializer/media.go` 第 80–81、93–94 行）：

- `/media/<id>/<file_name>`
- `/media/<id>/thumbnail/<thumbnail_path>`

`controllers/api/media/serve.go` 的 `Serve`（第 23–31、41 行起）处理 `GET /media/:id/*file`。`router.go` 第 938–940 行同时注册 GET 与 HEAD。本地文件流式响应使用 `Cache-Control: public, max-age=31536000, immutable`（`serve.go` 第 147 行）。`seo.statusImage`（`seo/resolve.go` 第 649–657 行）已用同一 `/media/<id>/<file_name>` 形式写 og:image。

远程附件在 `RemoteUrl != "" && FilePath == ""` 时改走代理（`serializer/media.go` 第 86–102 行）：`mediaproxy.URL` 生成 `/proxy/media/<token>`（`mediaproxy/mediaproxy.go` 第 37、267–281 行）。

令牌过期（第 169–178 行 `ExpiryFor`）：Asia/Shanghai 日历日的**次日** 23:59:59。当天 00:00:00 签发的令牌存活 48h−1s，23:59:59 签发的存活正好 24h。`Open` 在过期后返回 `ErrExpired`（第 229–230 行）。`mediaproxy/serve/serve.go` 第 264–281 行对过期令牌返回 **HTTP 410**、`Cache-Control: no-store`，正文为 `media link expired; reload the post to get a new one`。代理自身还有按 IP 限流（第 50–52 行：`ipRate = 40`，`ipBurst = 120`）。

第一阶段保持远程代理行为不变。归档 HTML 对本地帖只输出本地 `/media/...` 链接。远程帖不进入归档列表与 sitemap；若普通 SPA 页将来为远程帖写正文，继续使用现有代理 URL，并在文档中标明这些 URL 会过期。

### 2.6 限流、超时与其它中间件

`cmd/community/main.go` 第 255–292 行的全局中间件包括 `SecurityHeadersMiddleware`、`APICompression`、`TimeoutMiddleware(30s)`、`FeedAdmissionMiddleware`、请求日志与体积限制。`FeedAdmissionMiddleware`（`middleware/feed_admission.go` 第 14–21 行）只拦截发帖类 POST。

`middleware.APIRateLimitMiddleware`（`middleware/ratelimit.go` 第 400–431 行）按路径挂在登录、收件箱、媒体上传等 API 上（`router.go` 第 172–193、440–451 行）。**SPA HTML、sitemap、robots.txt 目前没有按 IP 限流。** `middleware.RateLimit`（`middleware/compression.go` 第 110–132 行）是简单内存窗口实现，注释写明生产应使用 Redis。

归档页与分片 sitemap 会成为新的匿名读路径，必须补轻量按 IP 限流，并复用 `getRateLimitKey` 的 IP 分支（`middleware/ratelimit.go` 第 438–452 行）。`TimeoutMiddleware` 的 30 秒上限要求归档查询走索引、限制每页条数。

`SecurityHeadersMiddleware`（`middleware/security.go` 第 16–53 行）设置 CSP，其中 `style-src 'self' 'unsafe-inline'`，因此归档静态页可以使用内联 CSS。`script-src` 含 `'self'`；静态快照应完全省略脚本，而不是依赖 CSP 去拦。

---

## 3. 收录范围与隐私边界

实现时抽出单一函数（建议 `seo.ArchiveEligible` / 扩展现有 `Resolve`），供 SSR 正文、归档列表、sitemap、archive.org 静态页共用。禁止各入口各自拼 WHERE。

本地帖判定与现有 sitemap 一致：`accounts.domain IS NULL` 且 `statuses.domain IS NULL`，并且 `(reblog_id IS NULL OR reblog_id = 0)`。

### 3.1 账号状态真值表

下列“访客 UGC”指 `moderation.ugc_visibility_for_visitor`。`local` 与 `all` 对**本地**账号的归档结果相同。远程账号即使 `all` 也不进入归档列表与 sitemap。

| 账号状态 | SSR 正文（资料/帖） | 资料归档列表 | 用户目录 `/archive/users` | sitemap | robots / HTTP |
| --- | --- | --- | --- | --- | --- |
| 本地、未封禁、未申请删除、无 `no_index`、无 `require_signin_to_view`，UGC=`all` 或 `local` | 输出简介与符合条件的帖 | 列入 | 列入 | 列入资料 URL | 200，可索引 |
| 同上，但 UGC=`none` | 不输出用户正文 | 不提供归档页（404 或与现网登录墙一致的不可用页） | 不提供 | 仅保留首页与关于页 | `noindex`；robots 继续 `Disallow: /@` |
| `accounts.no_index` | 可按现网打开资料壳，但**不**输出可归档正文列表 | 不列入 | 不列入 | 不列入 | `noindex` |
| `require_signin_to_view` | 不输出简介与帖子正文 | 不列入 | 不列入 | 不列入 | 现网资料/帖为 200 + `noindex`（`seo/seo_test.go` 第 132–146 行） |
| `accounts.is_ban` 或本地 `users.is_ban` | 无 | 无 | 无 | 无 | 404（`findAccount`） |
| `deletion_requested_at` 非空 | 无 | 无 | 无 | 无 | 404 |
| `accounts.deleted_at` 非空 | 无 | 无 | 无 | 无 | 404 |
| 远程镜像（`domain` 非空） | 保持现网 `<head>` 行为；本方案不把远程正文写入归档 HTML | 不列入 | 不列入 | 不列入 | 按现网 `Resolve` |
| 暂停域名 | 无 | 无 | 无 | 无 | 资料 404；帖页按现网 `authorWithheld` |

`discoverable`、`locked` **不**作为归档排除条件。`locked` 只影响关注审批。

### 3.2 帖子可见性真值表

| 帖子状态 | SSR 正文 | 资料/标签归档列表 | sitemap | robots |
| --- | --- | --- | --- | --- |
| 本地 `public` 原帖，作者合格，UGC 允许访客 | 输出 | 列入 | 列入 `/@user/status/<id>` | 可索引 |
| 本地 `unlisted` 原帖，其余同上 | 输出 | 列入 | 列入 | 可索引（与现网 `indexableVisibility` 一致） |
| `private` | 不输出正文 | 不列入 | 不列入 | 现网 404 + `noindex` |
| `direct` | 不输出正文 | 不列入 | 不列入 | 现网 404 + `noindex` |
| 转发 / boost（`reblog_id > 0`） | 不把转发 URL 当作独立归档文档；可链到原文（若原文合格） | 不列入 | 不列入 | 现网 200 + `noindex` |
| `deleted_at` 非空 | 无 | 不列入 | 不列入 | 404 |
| `scheduled_at` 非空 | 无 | 不列入 | 不列入 | 404 |
| 作者 `no_index` 或 `require_signin_to_view` | 不输出正文 | 不列入 | 不列入 | `noindex` |
| 远程帖 | 本方案归档 HTML 不收录 | 不列入 | 不列入 | 保持现网 `<head>` |
| 引用帖 / 父帖不合格 | 当前帖仍可输出；引用或父帖位置只保留不含正文的说明，不输出被引用正文 | 只列当前帖 | 只列当前帖 | 当前帖按自身规则 |

内容警告与敏感媒体：正文仍输出，但默认折叠在 `<details>` 内（见第 5 节）。折叠不改变收录资格。

---

## 4. 详细架构设计

总体数据流：

```
请求
  ├─ archive.org 识别？ ──是──► 静态无 JS HTML（同一隐私门闩）
  └─ 否 ──► SPA 壳 + <head>（seo.Resolve）+ 可选 #app 内 SSR 正文
隐私门闩 seo.Resolve / ArchiveEligible
  ├─ HTML 归档分页
  └─ 后台生成的分片 sitemap（只读缓存）
```

普通浏览器与 Google/Bing 走同一 SPA 表示。archive.org 走静态表示。两种表示的**可见事实**相同（同一批 URL、同一批正文），差别只在是否携带 SPA 脚本。这是为 Wayback 回放准备的专用格式，响应必须带 `Vary: User-Agent, Via`。

### 4.1 P0-1 服务端预渲染公开页 HTML 正文

**接入点**：`spaFallback` 在 `seo.Resolve` 之后、`seo.Inject` 之前（或扩展 `Inject`）把正文写入 `<div id="app">`。建议新文件 `seo/body.go`，避免继续膨胀 `resolve.go`。

**Vue 挂载**：`app.mount('#app')` 会替换 `#app` 子节点。SSR 正文供无 JS 客户端与首屏阅读；浏览器执行 JS 后由 Vue 接管。验收必须确认：

1. 禁用 JS 时能读到作者、时间、正文、媒体链接。
2. 启用 JS 后页面功能与现网一致，控制台无因残留节点导致的挂载错误。
3. `#app` 内 SSR 根节点使用稳定属性，例如 `data-ssr="1"`，便于测试断言；Vue 挂载后该节点消失是预期行为。

**`<noscript>`**：在 `#app` 之外增加 `<noscript>`，内含指向 `/archive/users`、当前资料 `/@user/archive`、当前帖归档上下文的链接。即使将来有人清空 `#app`，无 JS 客户端仍有入口。

**所有 UA 同一 SPA HTML**（archive.org 除外，见第 5 节）。Google/Bing 与普通浏览器看到相同正文与链接。

**隐私**：只有 `Resolve` 判定为可向访客展示正文的页面才写 body。`statusTextHidden`、404、`noindex` 的登录墙页面保持空 `#app` 或仅保留现有 `<head>`。

**帖子页结构**（`/@user/status/<id>` 与数字别名）：

```html
<article>
  <p><a href="/@alice">Alice</a> <a href="/@alice">@alice</a></p>
  <p><a href="/@alice/status/10"><time datetime="2026-10-24T00:00:00Z">2026-10-24 00:00 UTC</time></a></p>
  <details>
    <summary>内容警告：……</summary>
    <div class="status-body"><!-- Status.ContentHTML 的输出 --></div>
  </details>
  <ul class="status-media">
    <li><a href="/media/12/photo.jpg"><img src="/media/12/thumbnail/thumb.jpg" alt="描述"></a></li>
  </ul>
  <ol class="status-poll"><li>选项 A（12 票）</li></ol>
  <p>引用：<a href="/@bob/status/8">@bob 的帖子</a></p>
  <p>回复：<a href="/@carol/status/3">查看上文</a></p>
  <p><a href="/@alice/archive">该用户的归档</a></p>
</article>
```

细则：

- 作者、显示名、纯文本字段一律 `html.EscapeString`。
- 正文使用 `Status.ContentHTML`（`models/status.go` 第 277–287 行）：本地纯文本经 `htmlsafe.RenderPlainText` 再 `Sanitize`；`content_format == "html"` 或导入 HTML 走 `htmlsafe.Sanitize`（`htmlsafe/htmlsafe.go` 第 69–75、219–226 行）。禁止把未消毒 HTML 写入页面。
- 内容警告用 `SpoilerTextPlain`（`models/status.go` 第 289–296 行），再转义后放入 `<summary>`。
- 无 CW 但 `Sensitive` 或附件 `MediaAttachment.Sensitive`（`models/media.go` 第 57 行）时，媒体放进 `<details><summary>敏感媒体</summary>`。
- 本地媒体只链 `serializer.ToMediaAttachment` 的稳定路径；仅输出 `ProcessPublishable()` 且文件名有效的附件。
- 投票：预加载 `Poll` 与 `Poll.Options`（`StatusLoadAllQuery`，`models/status.go` 第 1105–1115 行）。选项文本转义。归档页只展示选项与票数，不提供投票表单。
- 引用：`Quote` 不是外键（`models/status.go` 第 83–85 行），必须调用 `AttachQuotes`（第 1177–1178 行）。只链到合格的本地公开/不公开原帖。
- 父帖 / 线程：若 `InReplyToId` 指向合格的本地公开/不公开帖，输出 `<a href>`；否则省略正文，只保留“上文不可用”。
- 查询预算：单帖页固定次数查询（账号、帖子、附件、投票、一层引用、一层父帖）。禁止在渲染循环里按回复逐条查库。线程上下文最多列出有限条合格公开回复（建议 20），并链到 `/@user/archive`。

**资料页** `/@user`：转义后的简介。本地账号用 `Account.NoteHTML`（`models/account.go` 第 179–186 行）：有 `ImportedNoteHTML` 时 `htmlsafe.Sanitize`，否则 `htmlsafe.LocalOrRemote`。页面同时输出第一页公开+不公开帖（每条含 `<a href="/@user/status/<id>">`）以及 `<a href="/@user/archive">`。archive.org 静态快照的完整字段见第 5.2 节；普通 SPA 的 `#app` 正文至少包含简介、头像和第一页帖子链接。

**标签页** `/tags/:tag`：第一页合格本地帖 + `<a href="/tags/:tag/archive">`。隐藏标签保持现网 `noindex`，不输出帖列表。

**首页 / 探索**：输出指向 `/archive/users`、`/explore`、`/about` 的 `<a href>`，以及一小页本地公开帖链接。探索页的无限滚动不能作为唯一发现路径。

**缓存**：SPA 壳含构建哈希，继续 `Cache-Control: no-store`（`spa.go` 第 172–173 行）。archive.org 静态页使用第 5.3 节的缓存头。

**XSS**：模板层只插入已消毒 HTML 或已转义文本。集成测试注入 `<script>`、`javascript:` 链接，断言响应中不出现可执行脚本。

### 4.2 P0-2 纯 HTML 可爬取归档分页

新增路由（均支持 GET 与 HEAD）：

| 路径 | 作用 |
| --- | --- |
| `/archive/users` | 本地公开用户目录，键集分页 |
| `/@user/archive` | 该用户的 `public`+`unlisted` 原帖归档 |
| `/tags/:tag/archive` | 该标签下合格本地帖归档 |

查询参数：`max_id` 为上一页最后一条的 id（用户目录用账号 id，帖列表用帖 id）。排序 `id DESC`。每页 40–80 条，默认 40，与 `directoryDefaultLimit` / `directoryMaxLimit`（`controllers/api/account/directory.go` 第 19–20 行）对齐。

每页必须包含纯 HTML：

```html
<nav>
  <a href="/archive/users">用户目录</a>
  <a href="/@alice">资料页</a>
  <a href="/@alice/archive?max_id=120">更早</a>
  <a href="/@alice/archive">最新</a>
</nav>
<ol>
  <li><a href="/@alice/status/119">……摘要……</a> <time datetime="...">...</time></li>
</ol>
```

“更早 / Older” 指向更小的 id；“最新 / Newer” 回到无 `max_id` 的第一页。禁止只提供按钮或 JS 翻页。

**发现闭环**（无 sitemap 也能走完）：

1. `/` 与 `/archive/users` 链到每个合格本地用户。
2. 用户目录链到 `/@user` 与 `/@user/archive`。
3. 资料归档用 `max_id` 走到最旧一页。
4. 每条帖链到 `/@user/status/<id>`。
5. 帖页链回资料归档、父帖、引用帖、标签 `/tags/:tag` 与 `/tags/:tag/archive`。

**`classify` 变更**：

- `/archive/users` 识别为新的公开路由。
- `/@user/archive` 在 `len(parts)==2 && parts[1]=="archive"` 时识别。
- `/tags/:tag/archive` 在 `len(parts)==3 && parts[2]=="archive"` 时识别。

这些路径今天会被 `Resolve` 判 404，必须先改分类再挂 handler。

**`noindex,follow` 取舍**：归档分页是发现工具，不是独立作品。建议归档列表页输出 `noindex,follow`，把索引权重留给资料页、帖页和标签首页。爬虫仍跟随 `follow` 走到实体 URL。用户目录同样 `noindex,follow`。若产品希望目录本身被检索，可改为可索引，但默认采用 `noindex,follow` 以避免大量分页副本。

**HEAD**：归档 handler 对 HEAD 返回与 GET 相同的状态码和头，正文可空。`spaFallback` 已允许 HEAD（`spa.go` 第 87–88 行）。

**限流**：为 `/archive/`、`/@*/archive`、`/tags/*/archive`、`/sitemaps/` 增加按 IP 的轻量限流。建议每 IP 每分钟 60 次、突发 20，超限 429 并带 `Retry-After`。优先复用 `middleware.APIRateLimitMiddleware` 或同等 Redis/内存 limiter。Heritrix 会放慢速度；限流阈值应高于正常抓取、低于扫库。

**索引**（实现前用 `EXPLAIN` 核对，缺则补在线迁移）：

已有、应优先使用的索引：

- `idx_statuses_account_created_id`：`statuses(account_id, created_at, id)`（`migrate/scripts/slow_query_indexes.go` 第 120–121 行）
- `idx_statuses_account_visibility`：`statuses(account_id, visibility)`（`migrate/scripts/media_indexes.go` 第 152 行）
- `idx_statuses_visibility_created_id`（`slow_query_indexes.go` 第 122–123 行）
- `idx_status_tags_tag_status`：`status_tags(tag_id, status_id)`（第 62–63 行）
- `accounts.domain`、`accounts.is_ban`、`accounts.username`（`models/account.go` 第 46 行；`migrate/scripts/performance_indexes.go` 第 74 行；`media_indexes.go` 第 147 行）

归档分页按 `id` 键集翻页。若 `EXPLAIN` 显示无法用主键/`account_id` 提前停止，再增加例如 `statuses(account_id, id)` 或 `accounts(domain, id)` 的在线索引。用户目录按 `accounts.id` 键集扫描本地合格账号即可。

标签归档：`status_tags.tag_id` + `statuses.id < max_id`，再过滤可见性与作者。现有 `uidx_status_tags_status_tag` 是 `(status_id, tag_id)`（`models/status.go` 第 1614–1615 行），反向查找依赖 `idx_status_tags_tag_status`。

### 4.3 P0-3 分片 Sitemap Index

把 `/sitemap.xml` 从单一 `<urlset>` 升级为：

```xml
<?xml version="1.0" encoding="UTF-8"?>
<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <sitemap><loc>https://community.example/sitemaps/static.xml</loc></sitemap>
  <sitemap><loc>https://community.example/sitemaps/profiles-1.xml</loc></sitemap>
  <sitemap><loc>https://community.example/sitemaps/statuses-1.xml</loc></sitemap>
  <sitemap><loc>https://community.example/sitemaps/tags-1.xml</loc></sitemap>
</sitemapindex>
```

分片约定：

- `/sitemaps/static.xml`：`/`、`/about`。UGC 允许访客时再加 `/archive/users`（若目录本身 `noindex`，仍可列入以便发现，或只靠 HTML 链接；推荐列入 sitemap 以便不执行 JS 的爬虫发现目录）。
- `/sitemaps/profiles-<n>.xml`：合格本地资料 `/@user`。
- `/sitemaps/statuses-<n>.xml`：合格本地 `public`+`unlisted` 原帖 `/@user/status/<id>`。
- `/sitemaps/tags-<n>.xml`：至少有一条合格本地帖的非隐藏标签。

每片最多 50,000 个 URL，且未压缩体积不超过 50 MB。生成时按 `id` 键集分页（`WHERE id > ? ORDER BY id ASC LIMIT 50000`），禁止 `OFFSET`。每个 `<url>` 写 `<loc>` 与 `<lastmod>`（账号用 `updated_at`，帖用 `updated_at` 或 `created_at`，标签用最近一条合格帖时间）。

**生成与存储**：

- 继续由 `seo.Start` 在启动与周期任务中生成，管理员仍可通过现有 `POST /api/v1/admin/seo/sitemap` 强制重建（`seo/sitemap.go` 第 137–146 行）。
- 生成结果写入进程内存，并可选写入本地缓存目录（例如实例数据目录下的 sitemap 分片）。请求只读已生成字节。
- `Body`/`Serve` 路径禁止在请求线程里对 `statuses` 做全表扫描。缓存未就绪时返回 503 + `Retry-After`，不要同步扫库。
- 分片路由必须显式注册 GET/HEAD，因为 `.xml` 落在 `staticExtensions` 中，不能依赖 `spaFallback`。
- `/sitemap.xml` 与各分片保持 `Cache-Control: public, max-age=300`。
- UGC=`none` 时 index 只指向 `static.xml`，且 `static.xml` 只有首页与关于页。

**robots.txt**：

- 注册 `HEAD /robots.txt`，与 GET 返回相同头。
- 保留 `Sitemap: https://community.example/sitemap.xml`（index URL 不变，便于已收录的声明继续有效）。
- 通用 `User-agent: *` 规则保持现网语义，并在 UGC=`none` 时继续 `Disallow: /@` 与 `Disallow: /notes`。新增路径后，如需阻止通用爬虫抓归档分页，可另加规则；默认允许抓取，因为页面本身带 `noindex,follow`。

现有 `publicProfiles` 只统计 `public` 帖。升级后，仅有 `unlisted` 帖的合格本地用户也必须进入资料 sitemap 与用户目录。

### 4.4 P1 媒体链接与边缘（Cloudflare / WAF）

**本地媒体**：归档 HTML 与 SSR 正文只使用稳定的 `/media/<id>/<file_name>` 与缩略图路径。这些 URL 不过期，适合长期存档。

**远程代理**：`/proxy/media/<token>` 按第 2.5 节在次日 23:59:59（上海时区）过期，过期后 410。第一阶段不改代理协议、不把远程帖纳入归档。文档与验收中明确：Wayback 若保存了带代理 URL 的页面，日后回放图片可能失败。本地帖不依赖代理。

**Cloudflare / WAF 清单**（运维，不改应用默认安全策略）：

1. 确认 Bot Fight Mode、超级 Bot 对抗、AI 爬虫拦截没有把已验证的 Internet Archive 抓取一并拦下。
2. **禁止**仅凭可伪造的 `User-Agent: archive.org_bot` 或 `ia_archiver` 做 WAF 放行。
3. 若需放行，使用 Cloudflare 已验证机器人信号、或 archive.org 公布的出口地址，并限制到 GET/HEAD 的公开路径。
4. 应用层 archive.org 识别只用于选择 HTML 表示，不用于跳过鉴权、限流或隐私门闩。
5. 检查 WAF 是否拦截 `Via` 头或非常见 UA；Save Page Now 可能带 `Via: ... archive.org_bot ...`。
6. 确认 `/media/`、`/emoji-assets/`、`/card-images/`、`/api/v1/avatars/default/`、`/sitemap.xml`、`/sitemaps/`、`/robots.txt`、`/archive/` 未被挑战页替换。挑战页会被存档成验证码，而不是正文。

---

## 5. archive.org 专用支持

本节是 archive.org 的专项处理。它叠加在第 3–4 节的隐私门闩与 URL 集合之上，不扩大收录范围。

### 5.1 检测

在 `seo` 或独立小包中实现 `IsArchiveOrgRequest(r *http.Request) bool`，匹配任一条件即视为 archive.org 请求：

1. `User-Agent` 含子串 `archive.org_bot`（Heritrix 常用标识）。
2. `User-Agent` 含子串 `ia_archiver`（历史标识，仍可能出现）。
3. `Via` 含子串 `archive.org_bot`（Wayback “Save Page Now” 抓取时常见）。

匹配大小写不敏感，按子串查找，避免依赖完整 UA 格式。

**安全边界**：

- 识别结果只切换 HTML 表示与缓存头。
- 不因此放宽隐私、不因此跳过限流、不因此把 404 变成 200。
- 伪造 UA 最多得到同一份公开静态 HTML，拿不到额外字段。

**测试与预览**（生产默认关闭）：

- 推荐用 curl 显式设置 UA / Via，不在生产开放查询参数：

```bash
curl -sS -A "archive.org_bot/1.0" "https://community.example/@alice/status/10"
curl -sS -A "Mozilla/5.0" -H "Via: 1.1 web.archive.org (archive.org_bot)" \
  "https://community.example/@alice"
```

- 若需要浏览器预览静态模板，仅当环境变量 `SEO_ARCHIVE_PREVIEW=1`（名称实现时可调整）时，才接受请求头 `X-Archive-Preview: 1`。查询参数容易被缓存键忽略或被分享，默认不提供 `?archive_preview=`。预览响应仍走同一隐私门闩，并带 `X-Robots-Tag: noindex`。

### 5.2 无 JS 静态快照 HTML（Wayback 回放）

当 `IsArchiveOrgRequest` 为真，且页面属于访客可见的公开/不公开本地内容（或首页、关于、归档分页、用户目录）时，**不要**返回 SPA 壳。返回完整静态文档：

- 含 `<!doctype html>`、`<html>`、`<head>`（复用 `seo.Resolve` 的 title / description / canonical / robots）。
- `<body>` 内直接输出下文规定的资料/帖子/归档正文与导航。
- **省略** SPA 的 `<script type="module" ...>`、其它 `<script>`、以及 `<link rel="modulepreload">`。
- **省略** `frontend/index.html` 第 17 行的 `/theme-init.js`。
- 使用一小段内联 CSS（当前 CSP 允许 `style-src 'unsafe-inline'`），保证无外部 CSS 时仍可读。
- 内容警告与敏感媒体使用原生 `<details><summary>`，回放时无需 JS 即可展开。
- 不引用 `/api/v1/statuses`、`/api/v1/accounts` 等 JSON API，不依赖 Vue、Pinia 或前端路由。默认头像若只能走 `/api/v1/avatars/default/<seed>.png`（`defaultavatar.Path`，`defaultavatar/avatar.go` 第 34 行），仍用 `<img src>` 引用该稳定地址。

Wayback 回放时浏览器会执行存档中的脚本。只要静态快照不含 SPA 包，就不会出现 `mount('#app')` 清空正文、再请求本站 API 失败的情况。

普通浏览器与 Google/Bing 仍走 SPA 壳（可含 `#app` 内 SSR）。响应头：

```
Vary: User-Agent, Via
```

凡是可能因 archive.org 识别而改变正文的 URL 都必须带该 `Vary`，避免 CDN 或反向代理把静态快照与 SPA 壳混用。SPA 响应继续 `Cache-Control: no-store`。

静态模板的页眉页脚必须含纯 `<a href>`：

- `/archive/users`
- `/@user` 与 `/@user/archive`
- `/tags/:tag` 与 `/tags/:tag/archive`
- 父帖、引用帖、线程中的合格回复
- 本地媒体与表情资源
- 归档分页的 Older / Newer

这样 Heritrix 即使不读 sitemap，也能从首页走到每一位本地公开用户和每一条 `public`+`unlisted` 帖。

不合格页面（404、登录墙、`private`/`direct`、封禁账号）对 archive.org 返回与普通访客相同的状态码与 `noindex`，并且**不**输出正文。静态模板不得成为隐私旁路。

#### 5.2.1 长期保存原则

Wayback 快照记录的是**抓取当时**访客可见的公开状态。计数、投票、简介以该时刻数据库值为准，并在页面上用 `<time datetime>` 标明抓取或内容时间。账号日后删除或改名，不回溯改写已经生成的存档；本站在账号仍合格时持续提供可抓取快照，以便 archive.org 留下删除前的最后公开版本。

只写入访客可见的 `public` + `unlisted` 本地数据。线程里的 `private` / `direct` / 不合格作者节点整段省略，不留正文残片。

#### 5.2.2 本地静态资源必须是标准 HTML 标签

Heritrix 根据 HTML 中的 `src` / `href` / `poster` 发现二进制资源。静态快照禁止用 CSS `background-image`、禁止只写 JSON、禁止依赖 JS 再请求图片。

| 资源 | 稳定地址 | 标签 |
| --- | --- | --- |
| 帖子原文件 | `/media/<id>/<file_name>`（`serializer/media.go` 第 80–81 行） | 图片 `<img src alt>`，视频 `<video src poster controls>`，并附 `<a href>` |
| 帖子缩略图 | `/media/<id>/thumbnail/<thumbnail_path>`（第 93–94 行） | `<img src>` 或 `<video poster>` |
| 本地头像 / 横幅 | 本地账号的 `accounts.avatar` / `accounts.header`（`models/account.go` 第 50–53 行）；`proxiedAccountMedia` 对本地账号原样返回（`serializer/account.go` 第 409–414 行）。若已是本站 `/media/...` 或其它本站路径，直接使用 | `<img src alt>` |
| 默认头像 | `/api/v1/avatars/default/<seed>.png`（`defaultavatar/avatar.go` 第 34 行） | `<img src alt>` |
| 本地自定义表情 | `/emoji-assets/<file>`（`emojiasset/README.md`；`router.go` 第 941 行 GET/HEAD） | `<img src alt=":shortcode:">` |
| 链接卡片缩略图 | `/card-images/<32 hex>.(png\|jpg\|gif\|webp)`（`linkcard/serve.go` 第 12–22 行；`router.go` 第 943 行） | `<img src alt>` |

远程头像、远程表情若只能经 `/proxy/media/<token>` 取得，第一阶段仍可写出该 URL，但须在实现注释中标明令牌会过期（第 2.5 节）。本地资料与本地帖应优先全部落在上表的稳定路径上。

`htmlsafe` 的正文策略**不允许** `img`（`htmlsafe/htmlsafe.go` 第 41–42 行只放行 `p`、`br`、`span` 等）。因此自定义表情不能指望 `ContentHTML` 自己带出图片。正确顺序：

1. 先得到 `Status.ContentHTML` 的消毒结果。
2. 再按该帖 `Emojis` 关联（`models/status.go` 第 78 行，`StatusLoadAllQuery` 第 1112 行）把 `:shortcode:` 替换为上述 `<img>`。
3. 替换时只使用本站已存储、未禁用的表情 URL，并对 `src` / `alt` 做属性转义。

资料页显示名、简介中的自定义表情同样处理：先 `NoteHTML` / 转义，再替换短码。

#### 5.2.3 资料页静态快照

合格本地资料页至少包含：

- 横幅 `<img src="..." alt="">`（`accounts.header`，缺省可用站点默认横幅）。
- 头像 `<img src="..." alt="显示名">`。
- 显示名、`@username` 手柄。
- 简介 HTML：`Account.NoteHTML`，再补表情 `<img>`。
- 自定义资料字段：`accounts_extra.fields`（`models/account.go` 第 266、273–277 行的 `AccountExtra.Fields` / `AccountField.Name`、`Val`、`VerifiedAt`）。名称与值转义；值里的 `http`/`https` 链接可再消毒后输出 `<a href>`。`VerifiedAt` 非空时标注已验证。
- 加入日期：`accounts.created_at`，写成 `<time datetime="RFC3339">`。
- 计数：`AccountExtra.StatusesCount`、`FollowersCount`、`FollowingCount`（第 263–265 行）。这些是抓取当时的公开计数。`HideCollections` / `FollowersVisibility` / `FollowingVisibility`（第 65–72 行）只约束关注者/关注列表是否可浏览；快照输出计数数字，**不**输出粉丝名单。现网 `/@user/followers` 与 `/@user/following` 本身已是 `noindex`（`seo/resolve.go` 第 417–435 行）。
- 置顶帖：`pin_statuses`（`models/status.go` 第 1700–1708 行）。现网 `GET /api/v1/accounts/:id/statuses?pinned=true` 用 `id IN (SELECT status_id FROM pin_statuses WHERE account_id = ?)`（`controllers/api/account/statuses.go` 第 150–151 行）。快照只列出其中仍合格的 `public`+`unlisted` 原帖，每条含摘要与 `<a href="/@user/status/<id>">`。
- 第一页帖子列表与 `<a href="/@user/archive">`、Older/Newer 归档链接。

示例结构：

```html
<header>
  <img src="/media/3/banner.jpg" alt="">
  <img src="/media/2/avatar.png" alt="Alice">
  <h1>Alice</h1>
  <p>@alice</p>
  <p>加入于 <time datetime="2024-01-02T00:00:00Z">2024-01-02</time></p>
  <p>帖子 128 · 关注者 40 · 正在关注 12</p>
</header>
<div class="bio"><!-- NoteHTML + emoji img --></div>
<dl>
  <dt>网站</dt>
  <dd><a href="https://remote.example/alice">https://remote.example/alice</a></dd>
</dl>
<section>
  <h2>置顶</h2>
  <ol><li><a href="/@alice/status/10">……</a></li></ol>
</section>
<section>
  <h2>帖子</h2>
  <ol><li><a href="/@alice/status/119">……</a></li></ol>
  <p><a href="/@alice/archive">归档</a></p>
</section>
```

#### 5.2.4 帖子静态快照

合格本地帖页至少包含：

- 作者头像 `<img>`、显示名、手柄，均链到 `/@user`。
- 发布时间：`<time datetime="RFC3339">`，外层 `<a href="/@user/status/<id>">`。
- 若 `AttachEditFlags` 判定 `Edited == true`（`models/status.go` 第 86–88、1131–1171 行：以 `status_histories` 是否存在更早版本为准，**不能**单凭 `updated_at`），再输出编辑时间 `<time datetime="updated_at">已编辑</time>`。
- 内容警告 / 敏感媒体：`<details><summary>…</summary>…</details>`。
- 消毒后的 `ContentHTML`，并保留自定义表情 `<img>`。
- 本地附件：图片 `<img src alt>`（`alt` 用 `MediaAttachment.Description`，`models/media.go` 第 54 行）；视频 `<video src poster controls>`，`poster` 用缩略图路径；音频可用 `<audio src controls>` 加 `<a href>`。类型判断见 `GetMediaType`（`models/media.go` 第 83–93 行）。
- 投票：选项文本、`PollOption.Votes`（`models/poll.go` 第 46–51 行）、`Poll.ExpiresAt`（第 14 行）、是否多选 `Poll.Multiple`。只展示，不提供投票控件。
- 链接预览：读取 `status_cards` / `StatusCard`（`models/status_card.go` 第 8–23 行）的 `Title`、`Description`、`Url`、`ImageUrl`。同一卡片也会缓存在 `status_contents.card`（`models/status.go` 第 1280 行）。标题与描述转义；URL 仅允许 `http`/`https`；缩略图若已落在 `/card-images/` 则输出 `<img src>`。无卡片则省略该块。
- 引用：`AttachQuotes` 后，若被引帖合格，输出作者、摘要、`<a href>`；不合格则只写“引用的帖子不可用”，不泄露正文。
- 互动计数：`RepliesCount`、`ReblogsCount`、`FavouritesCount`（`models/status.go` 第 56–57、63 行）。这是抓取当时的公开计数。
- 线程：复用现网 context 的访客过滤思路（`controllers/api/status/context.go` 第 45–52、80–86 行：祖先最多 40、后代最多 60，再经可见性过滤）。静态快照只保留其中合格的本地 `public`+`unlisted` 节点，按时间顺序输出完整可读正文（或至少摘要+链到该帖快照）。若 `PinnedReplyId` 指向合格回复（`models/status.go` 第 61 行），将其标为置顶回复并排在回复列表前部。超出上限时给出指向相关帖页的 `<a href>`，避免一次渲染无限线程。

示例结构：

```html
<article>
  <p>
    <img src="/media/2/avatar.png" alt="Alice">
    <a href="/@alice">Alice</a>
    <a href="/@alice">@alice</a>
  </p>
  <p>
    <a href="/@alice/status/10">
      <time datetime="2026-10-24T00:00:00Z">2026-10-24 00:00 UTC</time>
    </a>
    <time datetime="2026-10-25T12:00:00Z">已编辑</time>
  </p>
  <details>
    <summary>内容警告：剧透</summary>
    <div class="status-body">
      正文
      <img src="/emoji-assets/blobcat.png" alt=":blobcat:" width="22" height="22">
    </div>
  </details>
  <figure>
    <img src="/media/12/photo.jpg" alt="海边">
    <a href="/media/12/photo.jpg">原图</a>
  </figure>
  <video src="/media/13/clip.mp4" poster="/media/13/thumbnail/thumb.jpg" controls></video>
  <ol>
    <li>选项 A — 12 票</li>
  </ol>
  <p>投票截止 <time datetime="2026-10-26T00:00:00Z">2026-10-26</time></p>
  <aside class="link-card">
    <a href="https://remote.example/story">
      <img src="/card-images/0123456789abcdef0123456789abcdef.png" alt="">
      <strong>标题</strong>
      <span>摘要</span>
      <span>remote.example</span>
    </a>
  </aside>
  <blockquote>
    <a href="/@bob/status/8">@bob：被引用帖摘要</a>
  </blockquote>
  <p>回复 3 · 转发 1 · 喜欢 9</p>
  <section>
    <h2>上文</h2>
    <article>……祖先帖……</article>
    <h2>回复</h2>
    <article>……合格回复……</article>
  </section>
</article>
```

SPA 的 `#app` 正文可以比静态快照略短（例如线程只列有限条并链到详情），但 archive.org 静态快照必须达到本节完整度，否则 Wayback 回放只能看到残缺页面。

### 5.3 归档友好的 HTTP 头

对 archive.org 的**公开且访客可见**快照：

- 使用 `Cache-Control: public, max-age=300`，替换 SPA 的 `no-store`。
- 保持 `Content-Type: text/html; charset=utf-8`。
- 继续发送现有安全头（`nosniff`、CSP 等）。

下列响应保持 `no-store`（或现网已有的 private 策略）：

- 需要登录的页面、管理与设置
- UGC=`none` 的用户内容页
- `require_signin_to_view`、`no_index` 导致不输出正文的页面
- 404 / 410
- 任何带会话 Cookie 且正文因登录态而变化的响应（本方案的归档 HTML 按访客视图生成，不因 Cookie 改变公开正文）

### 5.4 robots.txt 专用块

在通用规则之外增加独立块，便于单独调整 archive.org，而不改 `User-agent: *`：

```
User-agent: archive.org_bot
Disallow: /admin
Disallow: /settings
Allow: /
Allow: /@
Allow: /tags/
Allow: /archive/
Allow: /sitemaps/
Allow: /media/
Allow: /emoji-assets/
Allow: /card-images/
Allow: /api/v1/avatars/default/

User-agent: ia_archiver
Disallow: /admin
Disallow: /settings
Allow: /
Allow: /@
Allow: /tags/
Allow: /archive/
Allow: /sitemaps/
Allow: /media/
Allow: /emoji-assets/
Allow: /card-images/
Allow: /api/v1/avatars/default/
```

当 `moderation.ugc_visibility_for_visitor == "none"` 时，上述两块同样追加：

```
Disallow: /@
Disallow: /notes
Disallow: /tags/
Disallow: /archive/
```

并继续 `Disallow: /admin`、`Disallow: /settings`。`Allow: /media/`、`Allow: /emoji-assets/`、`Allow: /card-images/` 在 `none` 模式下仍可保留，因为这些地址本身还受各自 Serve handler 与附件是否可发布约束；若产品要求 `none` 时连媒体也不抓，再改为 Disallow。默认与“不暴露公开正文、归档页或 sitemap”的锁定决策对齐：用户内容路径全部 Disallow。

文件末尾继续输出 `Sitemap: https://community.example/sitemap.xml`。

### 5.5 与 SPA 渐进增强的关系

| 客户端 | HTML | 脚本 | 缓存 |
| --- | --- | --- | --- |
| 普通浏览器 | SPA 壳 + `#app` 内 SSR 正文 | 有，Vue 挂载后接管 | `no-store` |
| Google / Bing | 与普通浏览器相同 | 有 | `no-store` |
| Heritrix / `archive.org_bot` / `ia_archiver` / Save Page Now（`Via`） | 无 JS 静态快照 | 无 | `public, max-age=300`（仅公开可见页） |

Google/Bing 不走静态快照，因此不构成对搜索引擎的内容伪装。archive.org 识别依赖 UA/Via，属于存档客户端的专用表示。

---

## 6. 分阶段实施计划与验收

每阶段单独开 PR，先写失败测试再改实现。文档本 PR 不改应用代码。

### PR 1 — 隐私门闩与路由分类

- 抽出 `ArchiveEligible`（或等价 API），覆盖第 3 节真值表。
- 扩展 `seo.classify`，识别 `/archive/users`、`/@user/archive`、`/tags/:tag/archive`。
- 测试：`private`/`direct`/`noindex`/`require_signin_to_view`/封禁/申请删除/UGC=`none` 全部不可见；`public` 与 `unlisted` 均合格；远程账号与远程帖不合格。

### PR 2 — P0-1 SSR 正文

- 新增 `seo/body.go`，接入 `spaFallback`。
- 帖页、资料页、标签页、首页/探索输出第 4.1 节结构。
- 测试：响应含帖子 `<a href>`；禁用 JS 可读正文；启用 JS 后 Vue 挂载干净；XSS 载荷被消毒；查询次数有上限。

### PR 3 — archive.org 静态快照

- 实现 `IsArchiveOrgRequest`（UA + Via）。
- 静态模板：无 `<script>`、无 `modulepreload`、内联 CSS、`<details>`、页眉页脚链接。
- 资料快照达到第 5.2.3 节完整度；帖子快照达到第 5.2.4 节完整度。
- 本地头像、横幅、表情、帖子媒体、卡片缩略图全部以 `<img>` / `<video>` / `<a href>` 写出。
- `Vary: User-Agent, Via`；公开页 `Cache-Control: public, max-age=300`。
- 预览仅在显式环境变量下接受 `X-Archive-Preview`。
- 测试：带 `archive.org_bot` 或 `Via: archive.org_bot` 的响应不含 `type="module"` 与 `mount` 所需脚本；普通 UA 仍含 SPA 脚本；两种响应都不泄露不合格正文；伪造 UA 不能看到 `private` 正文；静态资料页含头像 `<img>`、字段与置顶链接；静态帖页含表情 `<img>`、媒体标签、投票、卡片与线程。

### PR 4 — HTML 归档分页与用户目录

- 实现三个归档路由、GET/HEAD、`max_id` 分页、Older/Newer 链接。
- 归档页 `noindex,follow`。
- 按 IP 限流。
- `EXPLAIN` 核对第 4.2 节索引。
- 测试：从 `/archive/users` 只跟随 `<a href>` 能走到最旧一页；列表不含不合格帖；HEAD 状态码与 GET 一致。

### PR 5 — 分片 sitemap 与 robots.txt

- `/sitemap.xml` 改为 sitemap index；注册 `/sitemaps/*.xml`。
- 后台键集生成，请求不扫库。
- 资料与帖分片包含仅有 `unlisted` 帖的用户及其 `unlisted` URL。
- `HEAD /robots.txt`；增加 archive.org 专用块；UGC=`none` 时收紧 Disallow。
- 更新 `seo/seo_test.go` 中“sitemap 不含 `/status/`”的断言。
- 测试：分片 URL 数 ≤ 50000；index 可走到全部合格帖；不合格 URL 计数为零。

### PR 6 — 媒体与运维核对

- 确认归档 HTML 只输出本地稳定媒体 URL。
- 文档化远程代理过期行为，第一阶段不改 `mediaproxy`。
- 按第 4.4 节做 Cloudflare / WAF 核对清单（运维，不把原始 UA 当放行条件）。

### 验收测试清单

- [ ] 无 JS 获取 `/@alice/status/<id>`，HTML 含作者、`<time>`、消毒后正文、本地媒体 `<a href>`。
- [ ] 同一 URL 对普通 UA 仍返回 SPA 壳；对 `archive.org_bot` 返回无脚本静态页。
- [ ] `Via` 含 `archive.org_bot` 时同样返回静态页。
- [ ] 静态页不含 `<script`、`modulepreload`、`/src/main.ts`、哈希 SPA 包路径。
- [ ] 静态页含 `<details><summary>` 包裹的内容警告。
- [ ] 静态页页眉页脚含 `/archive/users`、`/@user/archive`、父帖/引用/媒体链接。
- [ ] archive.org 资料快照含头像与横幅 `<img>`、显示名、手柄、简介 HTML、自定义字段、加入日期、三项计数、置顶帖与归档链接。
- [ ] archive.org 帖子快照含作者头像、精确 `<time datetime>`、已编辑标记（若有）、消毒正文、自定义表情 `<img>`、本地 `<img>`/`<video poster>`、投票选项与票数及截止时间、链接卡片、引用摘要、回复/转发/喜欢计数，以及访客可见的祖先与回复。
- [ ] 静态 HTML 中的本地资源 URL 均可被 GET 到对应二进制（`/media/`、`/emoji-assets/`、`/card-images/`、默认头像）。
- [ ] 响应含 `Vary: User-Agent`；archive.org 公开页为 `Cache-Control: public, max-age=300`；SPA 仍为 `no-store`。
- [ ] `private`、`direct`、转发、已删除、定时、封禁、申请删除、`no_index`、`require_signin_to_view` 的正文不出现在 SSR、归档列表、sitemap、静态快照中。
- [ ] UGC=`none` 时无公开正文、无归档页、sitemap 不含用户 URL，robots 对 archive.org 亦 Disallow `/@`。
- [ ] `public` 与 `unlisted` 本地帖都出现在资料归档与 statuses 分片中。
- [ ] 从 `/archive/users` 出发，只跟随 `<a href>` 能走完某用户直到最旧帖。
- [ ] sitemap index 指向的分片均可 GET/HEAD；单片不超过 50,000 URL。
- [ ] `HEAD /robots.txt` 返回 200；`HEAD /sitemap.xml` 保持可用。
- [ ] Vue 启用时资料页与帖页可正常交互，无挂载报错。
- [ ] 归档与分片路径触发按 IP 限流时返回 429。
- [ ] 注入脚本与事件处理器的帖子正文在 HTML 中不可执行。

### 非目标（本轮不做）

- 不把远程镜像资料或远程帖写入归档列表或 sitemap。
- 不在第一阶段改 `/proxy/media/<token>` 的过期策略。
- 不把 `discoverable` 当作归档收录条件。
- 不为 Google/Bing 单独输出静态快照。
- 不在生产默认开启查询参数预览。

---

## 7. 实现时的文件清单

| 文件 | 预期变更 |
| --- | --- |
| `seo/resolve.go` | 扩展 `classify`；继续作为隐私门闩 |
| `seo/body.go`（新建） | SSR 正文与静态快照渲染 |
| `seo/archive.go`（新建） | 归档分页查询与 HTML |
| `seo/sitemap.go` | sitemap index 与分片生成 |
| `seo/meta.go` | 如需支持 `noindex,follow` 与静态文档 head |
| `cmd/community/spa.go` | 接入正文渲染、archive.org 分支、`Vary` |
| `ugc_visibility.go` | robots.txt 专用块与 `none` 模式 |
| `router.go` | 注册归档、分片 sitemap、`HEAD /robots.txt` |
| `frontend/src/shared/router/routes.ts` | 若归档页也要给登录用户看 SPA 版，再补前端路由；纯服务端 HTML 可不进 Vue |
| `migrate/scripts/` | 仅当 `EXPLAIN` 证明缺索引时新增在线索引 |
| `seo/*_test.go`、`cmd/community/spa_test.go`、`ugc_visibility_test.go` | 按第 6 节补测试 |

前端 `PostCard.vue` / `TimelineFeed.vue` 的可爬取性由服务端 HTML 解决。若后续给卡片补上帖子 `<a href>`，属于渐进增强，不能替代服务端正文与归档分页。
