<script setup lang="ts">
import type { CallTranscriptSegment } from '../types'
import { formatTime } from '../utils/ui'

defineProps<{
  segments: CallTranscriptSegment[]
  emptyText?: string
}>()
</script>

<template>
  <template v-if="segments.length > 0">
    <div v-for="seg in segments" :key="seg.id" class="transcript-item">
      <div v-if="seg.translated" class="transcript-zh">{{ seg.translated }}</div>
      <div :class="seg.translated ? 'transcript-orig' : 'transcript-zh'">{{ seg.original }}</div>
      <div v-if="seg.error" class="transcript-err">翻译异常：{{ seg.error }}</div>
      <div class="transcript-meta">
        <span>对方语音</span>
        <span>{{ formatTime(seg.timestamp) }}</span>
      </div>
    </div>
  </template>
  <small v-else-if="emptyText" class="muted">{{ emptyText }}</small>
</template>
