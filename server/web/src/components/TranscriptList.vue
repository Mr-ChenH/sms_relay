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
    <div v-for="seg in segments" :key="seg.id" :class="['transcript-item', { 'is-partial': seg.partial }]">
      <template v-if="seg.translated">
        <div class="transcript-zh">
          {{ seg.translated }}<span v-if="seg.partial" class="transcript-cursor" aria-hidden="true"></span>
        </div>
        <div class="transcript-orig">{{ seg.original }}</div>
      </template>
      <template v-else>
        <div class="transcript-zh">
          {{ seg.original }}<span v-if="seg.partial" class="transcript-cursor" aria-hidden="true"></span>
        </div>
      </template>
      <div v-if="seg.error" class="transcript-err">翻译异常：{{ seg.error }}</div>
      <div class="transcript-meta">
        <span>
          对方语音
          <em v-if="seg.partial && !seg.translated" class="transcript-live-tag">翻译中…</em>
          <em v-else-if="seg.partial" class="transcript-live-tag">流式输出</em>
        </span>
        <span>{{ formatTime(seg.timestamp) }}</span>
      </div>
    </div>
  </template>
  <small v-else-if="emptyText" class="muted">{{ emptyText }}</small>
</template>
