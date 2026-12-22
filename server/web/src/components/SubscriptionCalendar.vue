<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { getServerDateParts, syncedNowMs, useServerClock } from '../composables/useServerClock'
import type { EsimSubscription } from '../types'
import { formatTime } from '../utils/ui'

const props = defineProps<{
  subscriptions: EsimSubscription[]
}>()

interface CalendarEventItem {
  id: string
  dateKey: string
  dayLabel: string
  title: string
  type: 'recharge' | 'sms_keepalive' | 'data_keepalive'
  subscription: EsimSubscription
}

const WEEKDAYS = ['一', '二', '三', '四', '五', '六', '日']
const { serverTimezone } = useServerClock()

const initParts = getServerDateParts(syncedNowMs())
const viewYear = ref(initParts.yearNum)
const viewMonth = ref(initParts.monthIndex) // 0..11
const userNavigatedMonth = ref(false)
const viewMode = ref<'grid' | 'agenda'>(
  typeof window !== 'undefined' && window.innerWidth < 768 ? 'agenda' : 'grid'
)
const selectedEvent = ref<CalendarEventItem | null>(null)
const selectedDayEvents = ref<{ dateKey: string; events: CalendarEventItem[] } | null>(null)

watch(serverTimezone, () => {
  if (!userNavigatedMonth.value) {
    const cur = getServerDateParts(syncedNowMs())
    viewYear.value = cur.yearNum
    viewMonth.value = cur.monthIndex
  }
})

function toDateKey(date: Date): string {
  const y = date.getFullYear()
  const m = String(date.getMonth() + 1).padStart(2, '0')
  const d = String(date.getDate()).padStart(2, '0')
  return `${y}-${m}-${d}`
}

const todayKey = computed(() => getServerDateParts(syncedNowMs()).dateKey)
const headingLabel = computed(() => `${viewYear.value} 年 ${String(viewMonth.value + 1).padStart(2, '0')} 月`)

const gridDays = computed(() => {
  const firstOfMonth = new Date(viewYear.value, viewMonth.value, 1)
  // Monday-first offset: Monday=0 .. Sunday=6
  const startOffset = (firstOfMonth.getDay() + 6) % 7
  const gridStart = new Date(viewYear.value, viewMonth.value, 1 - startOffset)

  const cells: Array<{
    date: Date
    key: string
    dayNumber: number
    inMonth: boolean
    isToday: boolean
  }> = []

  for (let i = 0; i < 42; i++) {
    const d = new Date(gridStart.getFullYear(), gridStart.getMonth(), gridStart.getDate() + i)
    const key = toDateKey(d)
    cells.push({
      date: d,
      key,
      dayNumber: d.getDate(),
      inMonth: d.getMonth() === viewMonth.value && d.getFullYear() === viewYear.value,
      isToday: key === todayKey.value
    })
  }
  return cells
})

const eventsByDate = computed(() => {
  const map = new Map<string, CalendarEventItem[]>()
  const cells = gridDays.value
  if (cells.length === 0) return map
  const rangeStart = new Date(cells[0].date.getFullYear(), cells[0].date.getMonth(), cells[0].date.getDate())
  const lastCell = cells[cells.length - 1].date
  const rangeEnd = new Date(lastCell.getFullYear(), lastCell.getMonth(), lastCell.getDate(), 23, 59, 59)

  for (const sub of props.subscriptions) {
    if (!sub.enabled) continue
    // Anchor projected occurrences on nextRunAt (matching backend initialSubscriptionRun) rather than past startAt
    const rawAnchorMs = Date.parse(sub.nextRunAt || sub.startAt)
    if (Number.isNaN(rawAnchorMs)) continue
    const interval = Math.max(1, Math.floor(sub.intervalDays || 30))
    const anchorParts = getServerDateParts(rawAnchorMs)
    const cursor = new Date(anchorParts.yearNum, anchorParts.monthIndex, anchorParts.dayNum)

    if (cursor < rangeStart) {
      const diffDays = Math.floor((rangeStart.getTime() - cursor.getTime()) / 86_400_000)
      const jumps = Math.floor(diffDays / interval)
      if (jumps > 0) {
        cursor.setDate(cursor.getDate() + jumps * interval)
      }
      while (cursor < rangeStart) {
        cursor.setDate(cursor.getDate() + interval)
      }
    }

    while (cursor <= rangeEnd) {
      const key = toDateKey(cursor)
      const typeLabel = sub.type === 'recharge' ? '充值' : (sub.type === 'data_keepalive' ? '流量保活' : '短信保活')
      const item: CalendarEventItem = {
        id: `${sub.id}-${key}`,
        dateKey: key,
        dayLabel: `${cursor.getMonth() + 1}月${cursor.getDate()}日`,
        title: `${typeLabel} · ${sub.profileName}`,
        type: sub.type,
        subscription: sub
      }
      const list = map.get(key)
      if (list) list.push(item)
      else map.set(key, [item])
      cursor.setDate(cursor.getDate() + interval)
    }
  }
  return map
})

const monthAgendaEvents = computed<CalendarEventItem[]>(() => {
  const monthPrefix = `${viewYear.value}-${String(viewMonth.value + 1).padStart(2, '0')}-`
  const list: CalendarEventItem[] = []
  for (const [key, items] of eventsByDate.value.entries()) {
    if (key.startsWith(monthPrefix)) {
      list.push(...items)
    }
  }
  return list.sort((a, b) => a.dateKey.localeCompare(b.dateKey))
})

function prevMonth() {
  userNavigatedMonth.value = true
  if (viewMonth.value === 0) {
    viewYear.value -= 1
    viewMonth.value = 11
  } else {
    viewMonth.value -= 1
  }
}

function nextMonth() {
  userNavigatedMonth.value = true
  if (viewMonth.value === 11) {
    viewYear.value += 1
    viewMonth.value = 0
  } else {
    viewMonth.value += 1
  }
}

function goToday() {
  userNavigatedMonth.value = false
  const cur = getServerDateParts(syncedNowMs())
  viewYear.value = cur.yearNum
  viewMonth.value = cur.monthIndex
}
</script>

<template>
  <div class="native-calendar">
    <div class="native-calendar-bar">
      <div class="toolbar">
        <button class="btn small" type="button" @click="prevMonth">‹</button>
        <button class="btn small" type="button" @click="goToday">今天</button>
        <button class="btn small" type="button" @click="nextMonth">›</button>
        <b class="native-calendar-title">{{ headingLabel }}</b>
      </div>
      <div class="filter-pills">
        <button :class="['pill-btn', { active: viewMode === 'grid' }]" type="button" @click="viewMode = 'grid'">月历</button>
        <button :class="['pill-btn', { active: viewMode === 'agenda' }]" type="button" @click="viewMode = 'agenda'">清单 ({{ monthAgendaEvents.length }})</button>
      </div>
    </div>

    <div v-if="viewMode === 'grid'" class="native-calendar-grid-wrap">
      <div class="native-calendar-weekdays">
        <span v-for="day in WEEKDAYS" :key="day">周{{ day }}</span>
      </div>
      <div class="native-calendar-grid">
        <div
          v-for="cell in gridDays"
          :key="cell.key"
          :class="['native-calendar-cell', { 'is-outside': !cell.inMonth, 'is-today': cell.isToday }]"
        >
          <span class="native-calendar-day">{{ cell.dayNumber }}</span>
          <div class="native-calendar-events">
            <button
              v-for="ev in (eventsByDate.get(cell.key) || []).slice(0, 2)"
              :key="ev.id"
              type="button"
              :class="['sx-subscription-event', ev.type]"
              :title="ev.title"
              @click="selectedEvent = ev"
            >
              <i></i><span>{{ ev.title }}</span>
            </button>
            <button
              v-if="(eventsByDate.get(cell.key)?.length || 0) > 2"
              type="button"
              class="native-calendar-more"
              @click="selectedDayEvents = { dateKey: cell.key, events: eventsByDate.get(cell.key) || [] }"
            >
              +{{ (eventsByDate.get(cell.key)?.length || 0) - 2 }} 项
            </button>
          </div>
        </div>
      </div>
    </div>

    <div v-else class="native-calendar-agenda">
      <button
        v-for="ev in monthAgendaEvents"
        :key="ev.id"
        type="button"
        :class="['sx-agenda-event', ev.type]"
        @click="selectedEvent = ev"
      >
        <div>
          <b>{{ ev.dayLabel }} · {{ ev.title }}</b>
          <small>{{ ev.subscription.deviceName }} · 每 {{ ev.subscription.intervalDays }} 天</small>
        </div>
        <span>{{ ev.subscription.type === 'recharge' ? (ev.subscription.rechargeAmount || '充值提醒') : (ev.subscription.type === 'data_keepalive' ? `Ping ${ev.subscription.keepaliveNumber || '1.1.1.1'} (${ev.subscription.keepaliveMessage || '60KB'})` : ev.subscription.keepaliveNumber) }}</span>
      </button>
      <div v-if="monthAgendaEvents.length === 0" class="empty muted">本月暂无已排期的充值提醒或保活任务。</div>
    </div>

    <div v-if="selectedDayEvents" class="modal-backdrop">
      <div class="card sx-event-detail">
        <div class="sx-event-detail-head">
          <div style="flex: 1; min-width: 0">
            <b>{{ selectedDayEvents.dateKey }} 排期清单</b>
            <small>共 {{ selectedDayEvents.events.length }} 项任务</small>
          </div>
          <button class="btn small" type="button" @click="selectedDayEvents = null">关闭</button>
        </div>
        <div class="native-calendar-agenda" style="margin-top: 10px">
          <button
            v-for="ev in selectedDayEvents.events"
            :key="ev.id"
            type="button"
            :class="['sx-agenda-event', ev.type]"
            @click="selectedEvent = ev; selectedDayEvents = null"
          >
            <div>
              <b>{{ ev.title }}</b>
              <small>{{ ev.subscription.deviceName }} · 每 {{ ev.subscription.intervalDays }} 天</small>
            </div>
          </button>
        </div>
      </div>
    </div>

    <div v-if="selectedEvent" class="modal-backdrop">
      <div class="card sx-event-detail">
        <div class="sx-event-detail-head">
          <span :class="selectedEvent.type"></span>
          <div style="flex: 1; min-width: 0">
            <b>{{ selectedEvent.title }}</b>
            <small>{{ selectedEvent.subscription.deviceName }} · {{ selectedEvent.dateKey }}</small>
          </div>
          <button class="btn small" type="button" @click="selectedEvent = null">关闭</button>
        </div>
        <dl>
          <dt>ICCID</dt><dd class="mono">{{ selectedEvent.subscription.iccid }}</dd>
          <dt>开始时间</dt><dd>{{ formatTime(selectedEvent.subscription.startAt) }}</dd>
          <dt>提醒周期</dt><dd>每 {{ selectedEvent.subscription.intervalDays }} 天</dd>
          <dt>下次执行</dt><dd>{{ formatTime(selectedEvent.subscription.nextRunAt) }}</dd>
          <dt>执行内容</dt><dd>{{ selectedEvent.subscription.type === 'recharge' ? (selectedEvent.subscription.rechargeAmount || '-') : (selectedEvent.subscription.type === 'data_keepalive' ? `Ping ${selectedEvent.subscription.keepaliveNumber || '1.1.1.1'} · 约 ${selectedEvent.subscription.keepaliveMessage || '60KB'}` : `${selectedEvent.subscription.keepaliveNumber} / ${selectedEvent.subscription.keepaliveMessage}`) }}</dd>
          <dt>备注</dt><dd>{{ selectedEvent.subscription.note || '-' }}</dd>
        </dl>
      </div>
    </div>
  </div>
</template>
