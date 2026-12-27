<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { ThreadStatus } from '../utils/UploadManager'
import { Progress } from '@/components/ui/progress'
import { X } from '@lucide/vue'
import { uploadManager } from '../utils/UploadManager'
import { formatBytes } from '@/lib/utils'

const props = defineProps<{
  thread: ThreadStatus
}>()

const isCancelling = ref(false)

watch(() => props.thread.FilePath, () => {
  isCancelling.value = false
})

const canCancel = computed(() => {
  return (
    props.thread.Status === 'uploading' ||
    props.thread.Status === 'hashing' ||
    props.thread.Status === 'checking' ||
    props.thread.Status === 'finalizing'
  )
})

function cancelThisFile() {
  if (isCancelling.value) return
  isCancelling.value = true
  uploadManager.cancelFile(props.thread.WorkerID, props.thread.FilePath)
}

const statusConfig = computed(() => {
  switch (props.thread.Status) {
    case 'error':
      return { color: 'text-destructive', bg: 'bg-destructive/10', label: 'Error' }
    case 'completed':
      return { color: 'text-primary', bg: 'bg-primary/10', label: 'Done' }
    case 'skipped':
      return { color: 'text-amber-700 dark:text-amber-300', bg: 'bg-amber-500/10', label: 'Skipped' }
    case 'uploading':
      if (props.thread.Attempt > 1) {
        return { color: 'text-orange-500', bg: 'bg-orange-500/10', label: `Retry ${props.thread.Attempt - 1}` }
      }
      if (props.thread.Message.startsWith('Paused')) {
        return { color: 'text-amber-500', bg: 'bg-amber-500/10', label: 'Paused' }
      }
      if (props.thread.Message.startsWith('Resuming')) {
        return { color: 'text-emerald-500', bg: 'bg-emerald-500/10', label: 'Resuming' }
      }
      return { color: 'text-blue-500', bg: 'bg-blue-500/10', label: 'Uploading' }
    case 'hashing':
      return { color: 'text-cyan-500', bg: 'bg-cyan-500/10', label: 'Hashing' }
    case 'checking':
      return { color: 'text-yellow-500', bg: 'bg-yellow-500/10', label: 'Checking' }
    case 'finalizing':
      return { color: 'text-purple-500', bg: 'bg-purple-500/10', label: 'Finalizing' }
    default:
      return { color: 'text-muted-foreground', bg: 'bg-muted', label: props.thread.Status }
  }
})

const uploadPercent = computed(() => {
  if (props.thread.Status === 'finalizing') {
    return 100
  }
  if (props.thread.Status !== 'uploading' || !props.thread.BytesTotal) {
    return null
  }
  return Math.min(100, Math.max(0, Math.round((props.thread.BytesUploaded / props.thread.BytesTotal) * 100)))
})

const fileSizeDisplay = computed(() => {
  if (props.thread.Status === 'finalizing') {
    return props.thread.Message || 'Committing...'
  }
  if (props.thread.Status !== 'uploading' || !props.thread.BytesTotal) {
    return null
  }
  const progress = `${formatBytes(props.thread.BytesUploaded)}/${formatBytes(props.thread.BytesTotal)}`
  if (props.thread.Message.startsWith('Paused') || props.thread.Message.startsWith('Resuming')) {
    return `${props.thread.Message} (${progress})`
  }
  return progress
})

const statusMessage = computed(() => props.thread.Message.replace(/^Error:\s*/, ''))
</script>

<template>
  <div class="px-2.5 py-2 bg-card border rounded-md">
    <!-- Top row: status badge + filename + cancel button -->
    <div class="flex items-center gap-2 mb-1">
      <img
        v-if="thread.Thumbnail"
        :src="thread.Thumbnail"
        alt=""
        class="size-6 rounded object-cover shrink-0 border border-border/60"
      >
      <span 
        :class="[
          'text-[10px] font-medium px-1.5 py-0.5 rounded shrink-0',
          statusConfig.color,
          statusConfig.bg
        ]"
      >
        {{ statusConfig.label }}
      </span>
      <span
        v-if="thread.FileName"
        class="flex-1 text-xs truncate"
        :title="thread.FilePath"
      >
        {{ thread.FileName }}
      </span>
      <span
        v-else
        class="flex-1 text-xs truncate text-muted-foreground"
      >
        {{ thread.Message }}
      </span>

      <!-- X cross mark: cancel this upload and move to next file -->
      <button
        v-if="canCancel"
        type="button"
        :disabled="isCancelling"
        :class="[
          'shrink-0 p-0.5 rounded transition-all focus:outline-none focus:ring-1 focus:ring-destructive/50',
          isCancelling
            ? 'opacity-30 cursor-not-allowed text-muted-foreground'
            : 'text-muted-foreground/60 hover:text-destructive hover:bg-destructive/15 active:scale-95'
        ]"
        title="Cancel this upload and proceed to next file"
        aria-label="Cancel this file upload"
        @click.stop="cancelThisFile"
      >
        <X :size="13" class="stroke-[2.5]" />
      </button>
    </div>

    <!-- Progress bar (only when uploading) -->
    <template v-if="uploadPercent !== null">
      <Progress
        :model-value="uploadPercent"
        class="h-1 mb-1"
      />
      <div class="flex justify-between text-[10px] text-muted-foreground tabular-nums">
        <span>{{ fileSizeDisplay }}</span>
        <span>{{ uploadPercent }}%</span>
      </div>
    </template>
    <p
      v-else-if="thread.Status === 'error' || thread.Status === 'skipped'"
      :class="[
        'mt-1 text-[11px] leading-snug break-words',
        thread.Status === 'error' ? 'text-destructive' : 'text-muted-foreground'
      ]"
    >
      {{ statusMessage }}
    </p>
  </div>
</template>
