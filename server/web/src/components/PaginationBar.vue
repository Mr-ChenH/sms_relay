<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import UiSelect, { type UiSelectOption } from './UiSelect.vue'

const props = withDefaults(
  defineProps<{
    page: number
    pageSize: number
    total: number
    pageSizeOptions?: number[]
    showPageSize?: boolean
    compact?: boolean
  }>(),
  {
    pageSizeOptions: () => [10, 20, 50],
    showPageSize: true,
    compact: false
  }
)

const emit = defineEmits<{
  change: [page: number]
  pageSizeChange: [pageSize: number]
}>()

const jumpPage = ref(String(props.page))
const totalPages = computed(() => Math.max(1, Math.ceil(props.total / props.pageSize)))
const safePage = computed(() => Math.min(Math.max(1, props.page), totalPages.value))
const rangeStart = computed(() => (props.total === 0 ? 0 : (safePage.value - 1) * props.pageSize + 1))
const rangeEnd = computed(() => Math.min(safePage.value * props.pageSize, props.total))
const visiblePages = computed(() => {
  const span = props.compact ? 2 : 4
  const half = Math.floor(span / 2)
  const start = Math.max(1, Math.min(safePage.value - half, totalPages.value - span))
  const end = Math.min(totalPages.value, start + span)
  return Array.from({ length: end - start + 1 }, (_, index) => start + index)
})

const pageSizeSelectOptions = computed<UiSelectOption[]>(() => {
  const uniqueSizes = Array.from(new Set([...props.pageSizeOptions, props.pageSize]))
    .filter((n) => Number.isFinite(n) && n > 0)
    .sort((a, b) => a - b)
  return uniqueSizes.map((option) => ({
    value: option,
    label: props.compact ? `${option}/页` : `${option} 条/页`
  }))
})

function onPageSizeSelected(nextValue: string | number) {
  const value = Number(nextValue)
  if (!Number.isNaN(value) && value > 0 && value !== props.pageSize) {
    emit('pageSizeChange', value)
  }
}

watch(
  () => props.page,
  (value) => {
    jumpPage.value = String(value)
  }
)

function goTo(page: number) {
  const next = Math.min(Math.max(1, page), totalPages.value)
  if (next !== props.page) emit('change', next)
}

function submitJump() {
  const value = Number.parseInt(jumpPage.value, 10)
  if (Number.isNaN(value)) {
    jumpPage.value = String(safePage.value)
    return
  }
  goTo(value)
  jumpPage.value = String(Math.min(Math.max(1, value), totalPages.value))
}
</script>

<template>
  <nav :class="['pagination', { 'is-compact': compact }]" aria-label="分页">
    <div class="pagination-summary">
      <span>共 {{ total.toLocaleString() }} 条</span>
      <span v-if="!compact && total">{{ rangeStart }}–{{ rangeEnd }}</span>
    </div>

    <div class="pagination-pages">
      <button v-if="!compact" class="pagination-button pagination-edge" type="button" title="第一页" :disabled="safePage <= 1" @click="goTo(1)">«</button>
      <button class="pagination-button" type="button" title="上一页" :disabled="safePage <= 1" @click="goTo(safePage - 1)">‹</button>
      <button
        v-for="item in visiblePages"
        :key="item"
        :class="['pagination-button', { active: item === safePage }]"
        type="button"
        :aria-current="item === safePage ? 'page' : undefined"
        @click="goTo(item)"
      >
        {{ item }}
      </button>
      <button class="pagination-button" type="button" title="下一页" :disabled="safePage >= totalPages" @click="goTo(safePage + 1)">›</button>
      <button v-if="!compact" class="pagination-button pagination-edge" type="button" title="最后一页" :disabled="safePage >= totalPages" @click="goTo(totalPages)">»</button>
    </div>

    <div class="pagination-options">
      <div v-if="showPageSize" class="pagination-size-wrap">
        <span v-if="!compact">每页</span>
        <UiSelect
          :model-value="pageSize"
          :options="pageSizeSelectOptions"
          size="xs"
          align="right"
          :min-menu-width="96"
          aria-label="每页显示条数"
          @update:model-value="onPageSizeSelected"
        />
      </div>
      <template v-if="!compact && totalPages > 1">
        <label class="pagination-jump">
          跳至
          <input
            v-model="jumpPage"
            inputmode="numeric"
            :aria-label="`跳转页码，共 ${totalPages} 页`"
            @keydown.enter="submitJump"
            @blur="submitJump"
          />
          页
        </label>
        <span>/ {{ totalPages }} 页</span>
      </template>
    </div>
  </nav>
</template>
