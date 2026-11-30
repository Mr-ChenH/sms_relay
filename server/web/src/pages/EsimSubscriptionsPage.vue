<script setup lang="ts">
import AppIcon from '../components/AppIcon.vue'
import SubscriptionCalendar from '../components/SubscriptionCalendar.vue'
import type { AppriseTarget, EsimSubscription, Page } from '../types'
import { formatTime, shortDeviceName, statusClass } from '../utils/ui'

defineProps<{
  subscriptions: EsimSubscription[]
  channels: AppriseTarget[]
  togglingId: string
  deletingId: string
}>()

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
    <div class="page-head">
      <div>
        <h1>订阅保活与排期月历</h1>
        <p>配置周期性充值提醒或自动切卡发短信保活（到期自动切至目标卡 → 发保活短信 → 切回原卡）。</p>
      </div>
      <div v-if="subscriptions.length > 0" class="toolbar">
        <button class="btn" type="button" @click="emit('navigate', 'routes')">配置提醒渠道</button>
        <button class="btn primary" type="button" @click="emit('openCreate')">
          <AppIcon name="plus" :size="15" />
          <span>新增保活策略</span>
        </button>
      </div>
    </div>

    <!-- Strategy Cards / List -->
    <div v-if="subscriptions.length > 0" class="card">
      <div class="card-head">
        <b>已配置的保活与提醒策略（{{ subscriptions.length }}）</b>
      </div>
      <div class="table-scroll">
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
            <tr v-for="sub in subscriptions" :key="sub.id">
              <td>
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
    </div>

    <div v-else class="card empty-hero-card">
      <span class="metric-icon is-info"><AppIcon name="calendar" :size="20" /></span>
      <b>尚未配置任何订阅保活策略</b>
      <p>针对海外保号卡配置如每 90 / 180 天自动切卡发送保活短信或推送充值提醒，彻底避免忘冲停机销号。</p>
      <div class="toolbar">
        <button class="btn primary" type="button" @click="emit('openCreate')">
          <AppIcon name="plus" :size="15" />
          <span>添加第一条保活策略</span>
        </button>
        <button class="btn" type="button" @click="emit('navigate', 'esim-profiles')">从号码台账按卡添加</button>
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
      <SubscriptionCalendar :subscriptions="subscriptions" />
    </div>
  </section>
</template>
