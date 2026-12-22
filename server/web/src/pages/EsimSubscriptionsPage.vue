<script setup lang="ts">
import { computed } from 'vue'
import AppIcon from '../components/AppIcon.vue'
import SubscriptionCalendar from '../components/SubscriptionCalendar.vue'
import type { AppriseTarget, Device, EsimProfile, EsimSubscription, Page } from '../types'
import { activeSimCarrierLabel, formatTime, shortDeviceName, statusClass } from '../utils/ui'

const deviceId = defineModel<string>('deviceId', { default: 'all' })

const props = defineProps<{
  subscriptions: EsimSubscription[]
  devices: Device[]
  profiles?: EsimProfile[]
  channels: AppriseTarget[]
  togglingId: string
  deletingId: string
}>()

const scopedDevice = computed(() =>
  deviceId.value && deviceId.value !== 'all' ? props.devices.find((d) => d.id === deviceId.value) ?? null : null
)

const visibleSubscriptions = computed(() =>
  deviceId.value === 'all' ? props.subscriptions : props.subscriptions.filter((sub) => sub.deviceId === deviceId.value)
)

const emit = defineEmits<{
  navigate: [page: Page]
  openCreate: []
  toggle: [sub: EsimSubscription]
  edit: [sub: EsimSubscription]
  delete: [sub: EsimSubscription]
}>()
</script>

<template>
  <section class="page subscriptions-page">
    <div v-if="scopedDevice" class="scope-focus-bar">
      <div class="toolbar" style="min-width: 0">
        <span :class="['quiet-dot', scopedDevice.status === 'online' ? 'ok' : '']"></span>
        <span>当前仅显示终端：<b>{{ shortDeviceName(scopedDevice.name, 20) }}</b></span>
        <span v-if="activeSimCarrierLabel(scopedDevice, profiles)" class="slot-tag">
          {{ activeSimCarrierLabel(scopedDevice, profiles) }}
        </span>
      </div>
      <button class="btn small" type="button" @click="deviceId = 'all'">查看全部终端 ({{ subscriptions.length }})</button>
    </div>

    <!-- Strategy Cards / List (Single clean header with actions) -->
    <div v-if="visibleSubscriptions.length > 0" :class="['card', { 'top-gap': Boolean(scopedDevice) }]">
      <div class="card-head">
        <b>已配置的保活与提醒策略（{{ visibleSubscriptions.length }}）</b>
        <div class="toolbar">
          <button class="btn small" type="button" @click="emit('navigate', 'routes')">通知渠道</button>
          <button class="btn small primary" type="button" @click="emit('openCreate')">
            <AppIcon name="plus" :size="14" />
            <span>新增策略</span>
          </button>
        </div>
      </div>
      <div class="table-scroll hide-tablet">
        <table>
          <thead>
            <tr>
              <th>终端</th>
              <th>目标 Profile</th>
              <th>类型 / 周期</th>
              <th>执行参数</th>
              <th>通知渠道</th>
              <th>下次执行</th>
              <th>状态</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="sub in visibleSubscriptions" :key="sub.id">
              <td class="nowrap">
                <b>{{ shortDeviceName(sub.deviceName, 18) }}</b>
                <small>{{ sub.country || '地区未填' }}</small>
              </td>
              <td>
                <b>{{ sub.profileName }}</b>
                <small class="mono nowrap">{{ sub.iccid }}</small>
                <small v-if="sub.note">{{ sub.note }}</small>
              </td>
              <td class="nowrap">
                <span :class="['status', sub.type === 'recharge' ? 'warn' : (sub.type === 'data_keepalive' ? 'ok' : 'info')]">
                  {{ sub.type === 'recharge' ? '充值提醒' : (sub.type === 'data_keepalive' ? '流量保活' : '短信保活') }}
                </span>
                <small>每 {{ sub.intervalDays }} 天</small>
              </td>
              <td class="mono">
                <template v-if="sub.type === 'recharge'">{{ sub.rechargeAmount || '-' }}</template>
                <template v-else-if="sub.type === 'data_keepalive'">Ping {{ sub.keepaliveNumber || '1.1.1.1' }} · 约 {{ sub.keepaliveMessage || '60KB' }}</template>
                <template v-else>{{ sub.keepaliveNumber || '-' }} · {{ sub.keepaliveMessage || '-' }}</template>
              </td>
              <td>
                {{ (sub.targetIds || []).map((id) => channels.find((target) => target.id === id)?.name || id).join('、') || '全部启用渠道' }}
              </td>
              <td class="nowrap">{{ formatTime(sub.nextRunAt) }}</td>
              <td>
                <span :class="['status', statusClass(sub.enabled ? sub.status : 'disabled')]">
                  {{ sub.enabled ? '启用中' : '已暂停' }}
                </span>
              </td>
              <td>
                <div class="subscription-row-actions">
                  <button class="btn small" type="button" :disabled="togglingId === sub.id" @click="emit('toggle', sub)">
                    {{ sub.enabled ? '暂停' : '启用' }}
                  </button>
                  <button class="btn small primary" type="button" @click="emit('edit', sub)">编辑</button>
                  <button class="btn small ghost-danger" type="button" :disabled="deletingId === sub.id" @click="emit('delete', sub)">
                    {{ deletingId === sub.id ? '删除中' : '删除' }}
                  </button>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- Tablet / Mobile Card View (<1200px) -->
      <div class="ledger-mobile-cards show-tablet">
        <article v-for="sub in visibleSubscriptions" :key="`m-${sub.id}`" class="ledger-mobile-card">
          <div class="feed-row-top">
            <div style="min-width: 0">
              <div class="toolbar" style="gap: 6px">
                <b>{{ sub.profileName }}</b>
                <span :class="['status', sub.type === 'recharge' ? 'warn' : (sub.type === 'data_keepalive' ? 'ok' : 'info')]">
                  {{ sub.type === 'recharge' ? '充值提醒' : (sub.type === 'data_keepalive' ? '流量保活' : '短信保活') }}
                </span>
              </div>
              <small class="mono">{{ sub.iccid }}</small>
            </div>
            <label class="ui-switch" :title="sub.enabled ? '点击暂停' : '点击启用'">
              <input
                type="checkbox"
                :checked="sub.enabled"
                :disabled="togglingId === sub.id"
                @change="(ev) => { (ev.target as HTMLInputElement).checked = sub.enabled; emit('toggle', sub) }"
              />
              <span class="ui-switch-track"></span>
            </label>
          </div>
          <div class="ledger-mobile-meta">
            <span>终端：{{ shortDeviceName(sub.deviceName, 18) }}</span>
            <span>周期：每 {{ sub.intervalDays }} 天</span>
            <span>下次：{{ formatTime(sub.nextRunAt) }}</span>
            <span>渠道：{{ (sub.targetIds || []).map((id) => channels.find((target) => target.id === id)?.name || id).join('、') || '全部启用渠道' }}</span>
          </div>
          <div class="sub-mobile-param mono">
            <template v-if="sub.type === 'recharge'">金额/套餐：{{ sub.rechargeAmount || '-' }}</template>
            <template v-else-if="sub.type === 'data_keepalive'">Ping {{ sub.keepaliveNumber || '1.1.1.1' }} · 约 {{ sub.keepaliveMessage || '60KB' }}</template>
            <template v-else>发往 {{ sub.keepaliveNumber || '-' }} · {{ sub.keepaliveMessage || '-' }}</template>
          </div>
          <small v-if="sub.note" class="muted">备注：{{ sub.note }}</small>
          <div class="toolbar" style="justify-content: flex-end">
            <button class="btn small primary" type="button" @click="emit('edit', sub)">编辑策略</button>
            <button class="btn small ghost-danger" type="button" :disabled="deletingId === sub.id" @click="emit('delete', sub)">
              {{ deletingId === sub.id ? '删除中' : '删除' }}
            </button>
          </div>
        </article>
      </div>
    </div>

    <div v-else :class="['card empty-hero-card', { 'top-gap': Boolean(scopedDevice) }]">
      <span class="metric-icon is-info"><AppIcon name="calendar" :size="20" /></span>
      <b>{{ deviceId !== 'all' ? '当前所选终端尚未配置保活策略' : '尚未配置任何订阅保活策略' }}</b>
      <p>针对海外保号卡配置如每 90 / 180 天自动切卡发送保活短信或推送充值提醒，彻底避免忘冲停机销号。</p>
      <div class="toolbar">
        <button class="btn primary" type="button" @click="emit('openCreate')">
          <AppIcon name="plus" :size="15" />
          <span>{{ deviceId !== 'all' ? '为当前终端添加保活策略' : '添加第一条保活策略' }}</span>
        </button>
        <button v-if="deviceId !== 'all' && subscriptions.length > 0" class="btn" type="button" @click="deviceId = 'all'">
          查看全部终端策略 ({{ subscriptions.length }})
        </button>
        <button v-else class="btn" type="button" @click="emit('navigate', 'esim-profiles')">从号码台账按卡添加</button>
      </div>
    </div>

    <!-- Interactive Monthly Keepalive Calendar -->
    <div class="card subscription-calendar top-gap">
      <div class="card-head calendar-panel-head">
        <div>
          <b>保活与充值排期月历</b>
          <small>自动推算未来周期执行日，点击事项可查看详细参数</small>
        </div>
        <div class="calendar-legend">
          <span><i class="recharge"></i>充值提醒</span>
          <span><i class="keepalive"></i>短信保活</span>
          <span><i class="data-keepalive"></i>流量保活</span>
        </div>
      </div>
      <SubscriptionCalendar :subscriptions="visibleSubscriptions" />
    </div>
  </section>
</template>
