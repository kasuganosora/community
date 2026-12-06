<script setup lang="ts">
import { computed, ref, watch, onBeforeUnmount } from 'vue'
import { safeGroupURL } from '../../domain/group'
import { groupAvatarMediaKey, retainGroupAvatarMedia } from '../groupAvatarMedia'
const props = withDefaults(defineProps<{ name: string; url?: string; size?: number }>(), { size: 42 })
const source = ref('')
const failed = ref(false)
let releaseHeld: (() => void) | undefined
let heldKey = ''
let ticket = 0
const hue = computed(() => [...props.name].reduce((hash, char) => ((hash * 31) + char.codePointAt(0)!) | 0, 0) % 360)
watch(() => props.url, raw => {
  const key = groupAvatarMediaKey(raw)
  if (key && key === heldKey) return
  const mine = ++ticket
  source.value = ''; failed.value = false
  releaseHeld?.(); releaseHeld = undefined; heldKey = ''
  const url = safeGroupURL(raw)
  if (!url) return
  if (!key) { source.value = url; return }
  const lease = retainGroupAvatarMedia(raw)
  heldKey = key
  releaseHeld = lease.release
  if (lease.objectURL) source.value = lease.objectURL
  void lease.ready.then(objectURL => { if (mine === ticket) source.value = objectURL })
}, { immediate: true })
onBeforeUnmount(() => { ticket++; releaseHeld?.(); releaseHeld = undefined; heldKey = '' })
</script>
<template><span class="group-avatar" :style="{ width: `${size}px`, height: `${size}px`, '--avatar-hue': hue }" aria-hidden="true"><img v-if="source && !failed" :src="source" alt="" referrerpolicy="no-referrer" @error="failed = true" /><span v-else>{{ [...name.trim()].slice(0, 1).join('') || '#' }}</span></span></template>
<style scoped>
.group-avatar { display:inline-grid; place-items:center; flex:none; overflow:hidden; border-radius:30%; background:hsl(var(--avatar-hue) 48% 90%); color:hsl(var(--avatar-hue) 55% 28%); font-size:1.1rem; font-weight:650; }.group-avatar img { width:100%; height:100%; object-fit:cover; }
</style>
