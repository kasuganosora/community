<script setup lang="ts">
import { displayAccount } from '@/shared/utils/accountDisplay'
import { wasEdited } from '@/shared/utils/format'
import PostReactions from '@/shared/components/post/PostReactions.vue'
import EmojiText from '@/shared/components/common/EmojiText.vue'
import { ref, computed, onMounted, onBeforeUnmount, watch, nextTick } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import type { MastodonStatus } from '@/shared/types/mastodon'
import { postApi } from '../../infrastructure/postApi'
import { canBoost, visibilityOption, DIRECT_SCOPE } from '../../domain/compose'
import { useAuthStore } from '@/domains/auth/presentation/stores/authStore'
import { useUiChrome } from '@/shared/composables/useUiChrome'
import { MessagePlugin } from '@/shared/ui/feedback'
import ReportDialog from '@/domains/user/presentation/components/ReportDialog.vue'
import {
  useStatusActions, applyStatusUpdate, deletedStatusIds, editedStatuses,
  markStatusDeleted, refreshStreamedStatus,
} from '../../presentation/composables/useStatusActions'
import { useFeedStream, type FeedStreamStatus } from '@/shared/composables/useFeedStream'
import PostCard from '@/shared/components/post/PostCard.vue'
import AccountLink from '@/shared/components/common/AccountLink.vue'
import PostContent from '@/shared/components/post/PostContent.vue'
import PostActions from '@/shared/components/post/PostActions.vue'
import PostComposer from '@/shared/components/post/PostComposer.vue'
import FilteredNotice from '@/shared/components/post/FilteredNotice.vue'
import UserAvatar from '@/shared/components/common/UserAvatar.vue'
import { sessionEpoch } from '@/shared/api/sessionScope'
import { mergeById } from '@/shared/utils/pagination'
import { setDocumentTitle } from '@/shared/router/documentTitle'

import { t } from '@/shared/i18n'
const route = useRoute()
const router = useRouter()
const authStore = useAuthStore()
const { openQuote } = useUiChrome()
const reporting = ref(false)

const status = ref<MastodonStatus | null>(null)
const ancestors = ref<MastodonStatus[]>([])
const descendants = ref<MastodonStatus[]>([])
const pinnedReplyId = ref<string | null>(null)
const replySort = ref<'chronological' | 'hot'>('chronological')
const authorOnly = ref(false)
const pinReplyBusy = ref<string | null>(null)
const loading = ref(true)
const error = ref<string | null>(null)
// The author requires sign-in to view their posts (visitor only).
const signinRequired = ref(false)
const contextLoading = ref(false)
const contextError = ref<string | null>(null)
const replyComposer = ref<InstanceType<typeof PostComposer>>()

// The status actually shown: the reblogged original if the id is a reblog,
// with any edit made in this session applied.
const mainStatus = computed(() => {
  const base = status.value?.reblog ?? status.value
  if (!base) return null
  const edited = editedStatuses.get(base.id)
  return edited ? { ...base, ...edited } : base
})
const heading = computed(() => mainStatus.value?.visibility === 'direct' ? t('post.PostDetailPage.s15') : t('post.PostDetailPage.s16'))
const isOwn = computed(() => !!mainStatus.value && mainStatus.value.account.id === authStore.currentUser?.id)
const visibility = computed(() => {
  const v = mainStatus.value?.visibility
  return v && v !== 'public' ? visibilityOption(v) : null
})
const filterMarks = computed(() => {
  const marks = new Set<NonNullable<MastodonStatus['filtered']>[number]>()
  for (const item of [status.value, mainStatus.value]) {
    for (const mark of item?.filtered ?? []) marks.add(mark)
  }
  return [...marks]
})

// All status arrays (ancestors + descendants + main status) need updates;
// the helper applies to whichever array contains the matching id.
const allLists = () => [ancestors.value, descendants.value]
const { toggleReblog, toggleFavourite, toggleBookmark } = useStatusActions((id, updates) => {
  for (const list of allLists()) applyStatusUpdate(list, id, updates)
  if (status.value?.id === id) {
    Object.assign(status.value, updates)
  } else if (status.value?.reblog?.id === id) {
    Object.assign(status.value.reblog, updates)
  }
})

// Version guard — prevents a stale response (from navigating between
// posts quickly) from overwriting newer post data.
let requestVersion = 0
let contextVersion = 0

async function loadContext(replaceDescendants = false) {
  if (contextLoading.value && !replaceDescendants) return
  const version = requestVersion, contextRequest = ++contextVersion
  const statusId = route.params.statusId as string
  const current = () => version === requestVersion && contextRequest === contextVersion
  contextLoading.value = true
  contextError.value = null
  try {
    const data = await postApi.getContext(statusId, {
      sort: replySort.value,
      author_only: authorOnly.value,
    })
    if (!current()) return
    ancestors.value = data.ancestors
    pinnedReplyId.value = data.pinned_reply_id ?? null
    // A reply sent while the context request was pending is already visible unless explicitly re-sorting/filtering.
    descendants.value = replaceDescendants ? data.descendants : mergeById(data.descendants, descendants.value)
  } catch (e) {
    if (current()) contextError.value = e instanceof Error ? e.message : t('post.PostDetailPage.s17')
  } finally {
    if (current()) contextLoading.value = false
  }
}

function setReplySort(mode: 'chronological' | 'hot') {
  if (replySort.value === mode) return
  replySort.value = mode
  void loadContext(true)
}

function toggleAuthorOnly() {
  authorOnly.value = !authorOnly.value
  void loadContext(true)
}

function canPinReply(reply: MastodonStatus): boolean {
  if (!isOwn.value || !mainStatus.value) return false
  if (reply.visibility === 'direct') return false
  if ((mainStatus.value.visibility === 'public' || mainStatus.value.visibility === 'unlisted') && reply.visibility === 'private') {
    return false
  }
  return true
}

async function togglePinReply(reply: MastodonStatus) {
  if (!mainStatus.value || !isOwn.value || pinReplyBusy.value) return
  pinReplyBusy.value = reply.id
  try {
    if (pinnedReplyId.value === reply.id) {
      await postApi.unpinReply(mainStatus.value.id)
      pinnedReplyId.value = null
      MessagePlugin.success(t('post.ReplyGovernance.unpinned'))
    } else {
      await postApi.pinReply(mainStatus.value.id, reply.id)
      pinnedReplyId.value = reply.id
      MessagePlugin.success(t('post.ReplyGovernance.pinned'))
    }
    void loadContext(true)
  } catch (e) {
    MessagePlugin.error(e instanceof Error && e.message ? e.message : t('post.ReplyGovernance.pinFailed'))
  } finally {
    pinReplyBusy.value = null
  }
}

async function loadPost() {
  const myVersion = ++requestVersion
  const statusId = route.params.statusId as string
  loading.value = true
  error.value = null
  signinRequired.value = false
  status.value = null
  ancestors.value = []; descendants.value = []; pinnedReplyId.value = null
  replySort.value = 'chronological'; authorOnly.value = false
  contextLoading.value = false; contextError.value = null
  void loadContext()
  try {
    const statusData = await postApi.getStatus(statusId)
    if (myVersion !== requestVersion) return
    status.value = statusData
  } catch (e) {
    if (myVersion !== requestVersion) return
    console.error('Failed to load post:', e)
    const code = (e as { response?: { status?: number } })?.response?.status
    if (code === 401 && (e as { response?: { data?: { code?: string } } })?.response?.data?.code === 'SIGNIN_REQUIRED') {
      signinRequired.value = true
      return
    }
    error.value = code === 404 ? t('post.PostDetailPage.s18') : code === 403 ? t('post.PostDetailPage.s19') : t('post.PostDetailPage.s20')
    status.value = null
  } finally {
    if (myVersion === requestVersion) {
      loading.value = false
    }
  }
  if (myVersion === requestVersion && status.value && route.query.reply) {
    await nextTick()
    replyComposer.value?.focus()
  }
}

onMounted(loadPost)
onBeforeUnmount(() => { ++requestVersion; ++contextVersion })
watch(() => route.params.statusId, (id) => { if (id) loadPost() })
watch(sessionEpoch, () => { void loadPost() }, { flush: 'sync' })
watch(heading, (title) => { setDocumentTitle(title) })

// The notification socket only refreshes the badge. Replies from followed
// accounts, and replies that mention you, are already delivered as status ids
// on the home stream. While this thread is open, append those that belong here.
const streamTarget = computed(() => authStore.currentUser ? 'stream=user' : '')
const streamedReplyLoads = new Set<string>()

function routeStatusId(): string {
  const id = route.params.statusId
  return typeof id === 'string' ? id : ''
}

function focusedIds(): Set<string> {
  const ids = new Set<string>()
  const routeId = routeStatusId()
  if (routeId) ids.add(routeId)
  if (status.value?.id) ids.add(status.value.id)
  if (status.value?.reblog?.id) ids.add(status.value.reblog.id)
  return ids
}

/** Statuses a new row can reply to: the open post and replies already shown under it. */
function replyParentIds(): Set<string> {
  const ids = focusedIds()
  for (const item of descendants.value) ids.add(item.id)
  return ids
}

function threadContains(id: string): boolean {
  if (focusedIds().has(id)) return true
  return ancestors.value.some(item => item.id === id) || descendants.value.some(item => item.id === id)
}

function bumpReplyCount(parentId: string | null | undefined) {
  if (!parentId) return
  const bump = (item: MastodonStatus | null | undefined) => {
    if (item?.id === parentId) item.replies_count = (item.replies_count || 0) + 1
  }
  bump(status.value)
  bump(status.value?.reblog)
  for (const item of ancestors.value) bump(item)
  for (const item of descendants.value) bump(item)
}

/** Insert one reply in the same tree order a refresh would use, without duplicating it. */
function insertReply(reply: MastodonStatus) {
  if (!reply?.id || reply.reblog?.id || threadContains(reply.id)) return
  const parentId = reply.in_reply_to_id == null ? '' : String(reply.in_reply_to_id)
  if (!parentId || !replyParentIds().has(parentId)) return
  const list = descendants.value
  if (focusedIds().has(parentId)) {
    list.push(reply)
  } else {
    const start = list.findIndex(item => item.id === parentId)
    if (start < 0) {
      list.push(reply)
      bumpReplyCount(parentId)
      return
    }
    let end = start + 1
    const subtree = new Set([parentId])
    while (end < list.length && list[end]?.in_reply_to_id && subtree.has(String(list[end].in_reply_to_id))) {
      subtree.add(list[end].id)
      end++
    }
    list.splice(end, 0, reply)
  }
  bumpReplyCount(parentId)
}

async function adoptStreamedReply(id: string) {
  if (threadContains(id) || streamedReplyLoads.has(id)) return
  streamedReplyLoads.add(id)
  const epoch = sessionEpoch.value
  try {
    const reply = await postApi.getStatus(id, { background: true })
    if (epoch !== sessionEpoch.value) return
    if (authorOnly.value && reply.account.id !== mainStatus.value?.account.id) return
    insertReply(reply)
  } catch { /* hidden, deleted, or not a reply in this thread */ }
  finally { streamedReplyLoads.delete(id) }
}

function onStreamedStatus(message: FeedStreamStatus) {
  const id = message.id
  if (!/^\d+$/.test(id)) return
  if (message.event === 'delete') {
    if (!threadContains(id)) return
    ancestors.value = ancestors.value.filter(item => item.id !== id)
    descendants.value = descendants.value.filter(item => item.id !== id)
    if (pinnedReplyId.value === id) pinnedReplyId.value = null
    if (focusedIds().has(id)) markStatusDeleted(id)
    return
  }
  if (message.event === 'status.update') {
    if (threadContains(id)) void refreshStreamedStatus(id)
    return
  }
  if (message.event === 'update') return adoptStreamedReply(id)
}

/** After a real socket gap, pick up replies the live id path did not see. */
async function catchUpThread() {
  if (loading.value || contextLoading.value) return
  const version = requestVersion
  const statusId = routeStatusId()
  if (!statusId) return
  try {
    const data = await postApi.getContext(statusId, {
      sort: replySort.value,
      author_only: authorOnly.value,
    })
    if (version !== requestVersion || statusId !== routeStatusId()) return
    pinnedReplyId.value = data.pinned_reply_id ?? null
    for (const reply of data.descendants) insertReply(reply)
    contextError.value = null
  } catch { /* keep the open thread; the next gap tries again */ }
}

useFeedStream(streamTarget, async (reason) => {
  if (reason === 'gap') await catchUpThread()
}, { poll: false, onStatus: onStreamedStatus })

// Leave the page when the main post is deleted from its menu.
watch(() => mainStatus.value && deletedStatusIds.has(mainStatus.value.id), (gone) => {
  if (gone) goBack()
})

function onReplied(reply: MastodonStatus) {
  const parent = reply.in_reply_to_id ?? (status.value?.reblog ?? status.value)?.id
  insertReply(parent && parent !== reply.in_reply_to_id ? { ...reply, in_reply_to_id: parent } : reply)
}

function focusReply() {
  if (!authStore.currentUser) {
    router.push({ name: 'login', query: { redirect: route.fullPath } }).catch(() => {})
    return
  }
  replyComposer.value?.focus()
}

function goBack() {
  // A direct visit has no in-app history. Home is login-only, so a guest
  // returns to the author's public profile instead of the landing page.
  if (window.history.state?.back) {
    router.back()
    return
  }
  const username = route.params.username
  if (!authStore.currentUser && typeof username === 'string' && username) {
    router.push({ name: 'profile', params: { username } }).catch(() => {})
    return
  }
  router.push({ name: authStore.currentUser ? 'home' : 'landing' }).catch(() => {})
}

async function togglePin() {
  if (!mainStatus.value) return
  try {
    const updated = mainStatus.value.pinned ? await postApi.unpin(mainStatus.value.id) : await postApi.pin(mainStatus.value.id)
    status.value = updated
    MessagePlugin.success(updated.pinned ? t('post.PostDetailPage.s21') : t('post.PostDetailPage.s22'))
  } catch (e) {
    MessagePlugin.error(e instanceof Error && e.message ? e.message : t('post.PostDetailPage.s23'))
  }
}
</script>

<template>
  <div class="detail-page">
    <div class="page-header page-header--with-back">
      <button class="page-header__back-btn" @click="goBack" :aria-label="$t('post.PostDetailPage.s1')">
        <t-icon name="chevron-left" :size="20" />
      </button>
      <h1 class="page-header__title">{{ heading }}</h1>
    </div>

    <div v-if="loading" class="page-loading">
      <t-loading />
    </div>

    <div v-else-if="signinRequired" class="empty-state" data-testid="post-signin-required">
      <h2 class="empty-state__title">{{ $t('user.ProfilePage.signinRequired') }}</h2>
      <p class="empty-state__text">{{ $t('user.ProfilePage.signinRequiredHint') }}</p>
      <router-link :to="{ path: '/login', query: { redirect: route.fullPath } }" class="btn btn--primary">{{ $t('user.ProfilePage.signinRequiredAction') }}</router-link>
    </div>

    <div v-else-if="error" class="empty-state" role="alert">
      <div class="empty-state__icon">
        <t-icon name="error-circle" :size="48" />
      </div>
      <h2 class="empty-state__title">{{ $t('post.PostDetailPage.s2') }}</h2>
      <p class="empty-state__text">{{ error }}</p>
      <button type="button" class="btn btn--secondary btn--sm" @click="loadPost">{{ $t('post.PostDetailPage.s3') }}</button>
    </div>

    <template v-else-if="status && mainStatus">
      <!-- Ancestors (context above) -->
      <PostCard
        v-for="s in ancestors"
        :key="s.id"
        :status="s"
        :show-reply-context="false"
        @reblog="toggleReblog"
        @favourite="toggleFavourite"
        @bookmark="toggleBookmark"
      />

      <!-- Main post (highlighted) -->
      <article class="detail-main" :aria-label="$t('post.PostDetailPage.s4')">
        <div class="detail-main__header">
          <AccountLink :account="mainStatus.account" class="detail-main__avatar" :aria-label="$t('post.PostDetailPage.s5', [mainStatus.account.display_name || mainStatus.account.username])">
            <UserAvatar :account="mainStatus.account" :size="48" />
          </AccountLink>
          <div class="detail-main__user">
            <AccountLink :account="mainStatus.account" class="detail-main__name" :title="mainStatus.account.display_name || mainStatus.account.username"><EmojiText :text="mainStatus.account.display_name || mainStatus.account.username" :emojis="mainStatus.account.emojis" /></AccountLink>
            <AccountLink :account="mainStatus.account" class="detail-main__username">@{{ displayAccount(mainStatus.account.acct) }}</AccountLink>
          </div>
        </div>

        <FilteredNotice :marks="filterMarks">
          <PostContent :status="mainStatus" text-class="detail-main__content rich-text" />

          <div class="detail-main__time">
            <span v-if="visibility" class="detail-main__visibility" :title="visibility.label">
              <t-icon :name="visibility.icon" :size="14" />
              {{ visibility.label }}
              <span aria-hidden="true"> · </span>
            </span>
            <time :datetime="mainStatus.created_at">
              {{ new Date(mainStatus.created_at).toLocaleString(undefined, { year: 'numeric', month: 'long', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false }) }}
            </time>
            <span v-if="wasEdited(mainStatus)"> {{ $t('post.PostDetailPage.s6') }}</span>
            <button v-if="isOwn" type="button" class="btn btn--ghost btn--sm" @click="togglePin">{{ mainStatus.pinned ? $t('post.PostDetailPage.s7') : $t('post.PostDetailPage.s8') }}</button>
            <button v-else-if="authStore.currentUser" type="button" class="btn btn--ghost btn--sm" @click="reporting = true">{{ $t('post.PostDetailPage.s9') }}</button>
          </div>
          <p v-if="mainStatus.visibility === 'direct'" class="detail-main__scope">{{ DIRECT_SCOPE }}</p>

          <div class="detail-main__stats">
            <span v-if="canBoost(mainStatus.visibility)"><strong>{{ mainStatus.reblogs_count }}</strong> {{ $t('post.PostDetailPage.s10') }}</span>
            <span><strong>{{ mainStatus.favourites_count }}</strong> {{ $t('post.PostDetailPage.s11') }}</span>
            <span><strong>{{ mainStatus.replies_count }}</strong> {{ $t('post.PostDetailPage.s12') }}</span>
          </div>

          <PostReactions :status="mainStatus" />
          <PostActions
            :status="mainStatus"
            @reply="focusReply"
            @reblog="toggleReblog(mainStatus)"
            @favourite="toggleFavourite(mainStatus)"
            @bookmark="toggleBookmark(mainStatus)"
            @quote="openQuote(mainStatus)"
          />
        </FilteredNotice>
      </article>

      <div v-if="!authStore.currentUser" class="detail-reply-signin">
        <router-link data-testid="post-reply-signin" class="btn btn--primary" :to="{ name: 'login', query: { redirect: route.fullPath } }">{{ $t('user.ProfilePage.signinRequiredAction') }}</router-link>
      </div>
      <PostComposer v-else ref="replyComposer" :reply-to="mainStatus" @posted="onReplied" />

      <!-- Reply governance toolbar (chronological / hot sort + author-only filter) -->
      <div v-if="descendants.length || authorOnly || replySort === 'hot'" class="reply-toolbar">
        <div class="reply-toolbar__tabs" role="tablist">
          <button
            type="button"
            role="tab"
            class="reply-toolbar__chip"
            :class="{ 'is-active': replySort === 'chronological' }"
            :aria-selected="replySort === 'chronological'"
            @click="setReplySort('chronological')"
          >
            {{ $t('post.ReplyGovernance.sortTime') }}
          </button>
          <button
            type="button"
            role="tab"
            class="reply-toolbar__chip"
            :class="{ 'is-active': replySort === 'hot' }"
            :aria-selected="replySort === 'hot'"
            @click="setReplySort('hot')"
          >
            <t-icon name="trending-up" :size="13" />
            {{ $t('post.ReplyGovernance.sortHot') }}
          </button>
        </div>
        <button
          type="button"
          class="reply-toolbar__chip"
          :class="{ 'is-active': authorOnly }"
          :aria-pressed="authorOnly"
          @click="toggleAuthorOnly"
        >
          {{ $t('post.ReplyGovernance.authorOnly') }}
        </button>
      </div>

      <div v-if="contextLoading" class="page-loading" role="status" :aria-label="$t('post.PostDetailPage.s13')"><t-loading /></div>
      <div v-else-if="contextError" class="detail-context-error" role="alert">
        <span>{{ $t('post.PostDetailPage.s14', [contextError]) }}</span>
        <button type="button" class="btn btn--secondary btn--sm" @click="loadContext()">{{ $t('post.PostDetailPage.s3') }}</button>
      </div>

      <!-- Descendants (replies below) -->
      <div v-for="s in descendants" :key="s.id" class="reply-item" :class="{ 'reply-item--pinned': pinnedReplyId === s.id }">
        <div v-if="pinnedReplyId === s.id || canPinReply(s)" class="reply-item__bar">
          <span v-if="pinnedReplyId === s.id" class="reply-item__pinned-badge">
            <t-icon name="pin-filled" :size="13" />
            {{ $t('post.ReplyGovernance.pinnedBadge') }}
          </span>
          <span v-else />
          <button
            v-if="canPinReply(s)"
            type="button"
            class="btn btn--ghost btn--sm reply-item__pin-btn"
            :disabled="pinReplyBusy === s.id"
            @click="togglePinReply(s)"
          >
            {{ pinnedReplyId === s.id ? $t('post.ReplyGovernance.unpinReply') : $t('post.ReplyGovernance.pinReply') }}
          </button>
        </div>
        <PostCard
          :status="s"
          @reblog="toggleReblog"
          @favourite="toggleFavourite"
          @bookmark="toggleBookmark"
        />
      </div>
    </template>
    <ReportDialog v-if="reporting && mainStatus" v-model="reporting" :account-id="mainStatus.account.id" :status-id="mainStatus.id" />
  </div>
</template>

<style scoped>
.detail-page {
  min-height: 100dvh;
}
.detail-reply-signin {
  padding: var(--space-4);
  border-bottom: var(--hairline) solid var(--color-separator);
}
.reply-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-2);
  padding: var(--space-2) var(--gutter);
  border-bottom: 1px solid var(--color-separator);
}
.reply-toolbar__tabs {
  display: flex;
  align-items: center;
  gap: var(--space-1);
}
.reply-toolbar__chip {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 4px 10px;
  border: 1px solid var(--color-separator);
  border-radius: var(--radius-full, 999px);
  background: transparent;
  color: var(--color-label-secondary);
  font-size: var(--text-caption1, 12px);
  cursor: pointer;
}
.reply-toolbar__chip.is-active {
  background: var(--color-accent-soft, rgba(0, 122, 255, 0.12));
  border-color: var(--color-accent, #007aff);
  color: var(--color-accent-text, #007aff);
  font-weight: var(--weight-semibold, 600);
}
.reply-item--pinned {
  background: var(--color-accent-soft, rgba(0, 122, 255, 0.04));
}
.reply-item__bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: var(--space-2) var(--gutter) 0;
  font-size: var(--text-caption1, 12px);
}
.reply-item__pinned-badge {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  color: var(--color-accent-text, #007aff);
  font-weight: var(--weight-semibold, 600);
}
.reply-item__pin-btn {
  font-size: var(--text-caption1, 12px);
  padding: 2px 8px;
}
.detail-context-error {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--space-2);
  padding: var(--space-4) var(--gutter);
  color: var(--color-label-secondary);
}

/* The focused post steps up one size and gets more air; the surrounding
   thread stays at timeline scale so the hierarchy reads at a glance. */
.detail-main {
  padding: var(--space-4) var(--gutter) 0;
  box-shadow: inset 0 calc(-1 * var(--hairline)) 0 var(--color-separator);
}

.detail-main__header {
  display: flex;
  align-items: center;
  gap: var(--space-3);
  margin-bottom: var(--space-3);
}

.detail-main__avatar {
  flex-shrink: 0;
  border-radius: 50%;
  transition: transform var(--duration-release) var(--ease-out);
}

.detail-main__avatar:active {
  transform: scale(var(--press-scale));
  transition-duration: var(--duration-press);
}

.detail-main__user {
  flex: 1;
  min-width: 0;
}

.detail-main__name {
  display: block;
  font-size: var(--text-headline);
  line-height: var(--leading-headline);
  letter-spacing: var(--tracking-headline);
  font-weight: var(--weight-semibold);
  color: var(--color-label);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.detail-main__name :deep(span) {
  display: block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.detail-main__username {
  display: block;
  color: var(--color-label-secondary);
  font-size: var(--text-subhead);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.detail-main :deep(.detail-main__content) {
  font-size: var(--text-title-3);
  line-height: 1.45;
  letter-spacing: -0.012em;
  color: var(--color-label);
  margin-bottom: var(--space-4);
}

.detail-main :deep(.detail-main__content:lang(zh)) {
  line-height: var(--leading-cjk);
}

.detail-main__time {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  color: var(--color-label-secondary);
  font-size: var(--text-footnote);
  letter-spacing: var(--tracking-footnote);
  font-variant-numeric: tabular-nums;
  padding-bottom: var(--space-3);
}

.detail-main__visibility {
  display: inline-flex;
  align-items: center;
  gap: var(--space-1);
}

.detail-main__scope {
  margin: 0 0 var(--space-3);
  color: var(--color-label-secondary);
  font-size: var(--text-footnote);
  line-height: var(--leading-footnote);
}

.detail-main__stats {
  display: flex;
  flex-wrap: wrap;
  gap: var(--space-1) var(--space-5);
  padding: var(--space-3) 0;
  box-shadow: inset 0 var(--hairline) 0 var(--color-separator);
  color: var(--color-label-secondary);
  font-size: var(--text-subhead);
}

.detail-main__stats strong {
  color: var(--color-label);
  font-weight: var(--weight-semibold);
  font-variant-numeric: tabular-nums;
}

.detail-main :deep(.post-actions) {
  max-width: none;
  margin-top: 0;
  padding: var(--space-0) 0;
  box-shadow: inset 0 var(--hairline) 0 var(--color-separator);
}

.detail-main :deep(.post-actions .action-btn) {
  flex: 1;
  justify-content: center;
}
</style>
