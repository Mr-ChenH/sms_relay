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
      <div v-if="seg.translated" class="transcript-zh">
        {{ seg.translated }}<span v-if="seg.partial" class="transcript-cursor" aria-hidden="true"></span>
      </div>
      <div v-else-if="seg.partial && seg.original" class="transcript-streaming-hint">
        正在流式翻译…
      </div>
      <div :class="seg.translated || seg.partial ? 'transcript-orig' : 'transcript-zh'">
        {{ seg.original }}
      </div>
      <div v-if="seg.error" class="transcript-err">翻译异常：{{ seg.error }}</div>
      <div class="transcript-meta">
        <span>
          对方语音
          <em v-if="seg.partial" class="transcript-live-tag">实时流式</em>
        </span>
        <span>{{ formatTime(seg.timestamp) }}</span>
      </div>
    </div>
  </template>
  <small v-else-if="emptyText" class="muted">{{ emptyText }}</small>
</template>
