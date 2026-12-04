<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, watch } from 'vue'
import AppIcon from './AppIcon.vue'

export interface UiSelectOption {
  value: string | number
  label: string
  sub?: string
  meta?: string
  dot?: 'ok' | 'off' | 'warn' | 'danger'
  disabled?: boolean
}

const props = withDefaults(
  defineProps<{
    modelValue: string | number
    options: UiSelectOption[]
    placeholder?: string
    disabled?: boolean
    size?: 'xs' | 'sm' | 'md'
    block?: boolean
    align?: 'left' | 'right'
    minMenuWidth?: number
    ariaLabel?: string
    triggerClass?: string
    menuHeader?: string
  }>(),
  {
    placeholder: '请选择',
    disabled: false,
    size: 'md',
    block: false,
    align: 'left',
    minMenuWidth: 0,
    ariaLabel: '',
    triggerClass: '',
    menuHeader: ''
  }
)

const emit = defineEmits<{
  'update:modelValue': [value: string | number]
  change: [value: string | number]
}>()

const uid = `uiselect-${Math.random().toString(36).slice(2, 9)}`
const open = ref(false)
const activeIndex = ref(-1)
const triggerRef = ref<HTMLElement | null>(null)
const menuRef = ref<HTMLElement | null>(null)
const menuStyle = ref<Record<string, string>>({})
const openUpward = ref(false)

const selectedOption = computed(
  () => props.options.find((opt) => opt.value === props.modelValue) ?? null
)

function findFirstEnabled(from = 0, dir: 1 | -1 = 1): number {
  const len = props.options.length
  if (len === 0) return -1
  for (let step = 0; step < len; step++) {
    const idx = (from + dir * step + len) % len
    if (!props.options[idx].disabled) return idx
  }
  return -1
}

function updatePosition() {
  const trigger = triggerRef.value
  if (!trigger) return
  const rect = trigger.getBoundingClientRect()
  const vw = window.innerWidth
  const vh = window.innerHeight
  const pad = 8
  const gap = 5
  const targetWidth = Math.min(
    Math.max(rect.width, props.minMenuWidth || 0),
    vw - pad * 2
  )

  const estimatedRows = Math.min(props.options.length, 7)
  const hasSub = props.options.some((o) => Boolean(o.sub))
  const estimatedHeight = estimatedRows * (hasSub ? 46 : 34) + (props.menuHeader ? 30 : 0) + 12
  const actualHeight = menuRef.value?.offsetHeight || estimatedHeight

  const spaceBelow = vh - rect.bottom - pad
  const spaceAbove = rect.top - pad
  const flipUp = spaceBelow < Math.min(actualHeight, 260) && spaceAbove > spaceBelow
  openUpward.value = flipUp

  let left = props.align === 'right' ? rect.right - targetWidth : rect.left
  if (left + targetWidth > vw - pad) left = vw - pad - targetWidth
  if (left < pad) left = pad

  const style: Record<string, string> = {
    position: 'fixed',
    left: `${Math.round(left)}px`,
    minWidth: `${Math.round(targetWidth)}px`,
    maxWidth: `${Math.round(vw - pad * 2)}px`,
    zIndex: '160'
  }
  if (flipUp) {
    style.bottom = `${Math.round(vh - rect.top + gap)}px`
    style.maxHeight = `${Math.max(120, Math.min(320, Math.floor(spaceAbove - gap)))}px`
  } else {
    style.top = `${Math.round(rect.bottom + gap)}px`
    style.maxHeight = `${Math.max(120, Math.min(320, Math.floor(spaceBelow - gap)))}px`
  }
  menuStyle.value = style
}

function openMenu() {
  if (props.disabled || props.options.length === 0) return
  open.value = true
  const currentIdx = props.options.findIndex((o) => o.value === props.modelValue && !o.disabled)
  activeIndex.value = currentIdx >= 0 ? currentIdx : findFirstEnabled(0, 1)
  updatePosition()
  void nextTick(() => {
    updatePosition()
    scrollActiveIntoView()
  })
}

function closeMenu(restoreFocus = false) {
  if (!open.value) return
  open.value = false
  if (restoreFocus) {
    triggerRef.value?.focus()
  }
}

function toggleMenu() {
  if (open.value) closeMenu(false)
  else openMenu()
}

function selectOption(opt: UiSelectOption) {
  if (opt.disabled) return
  if (opt.value !== props.modelValue) {
    emit('update:modelValue', opt.value)
    emit('change', opt.value)
  }
  closeMenu(true)
}

function scrollActiveIntoView() {
  const menu = menuRef.value
  if (!menu || activeIndex.value < 0) return
  const el = menu.querySelector<HTMLElement>(`[data-opt-index="${activeIndex.value}"]`)
  el?.scrollIntoView({ block: 'nearest' })
}

function onTriggerKeyDown(ev: KeyboardEvent) {
  if (props.disabled) return
  if (!open.value) {
    if (['Enter', ' ', 'ArrowDown', 'ArrowUp'].includes(ev.key)) {
      ev.preventDefault()
      openMenu()
    }
    return
  }
  if (ev.key === 'Escape') {
    ev.preventDefault()
    ev.stopPropagation()
    closeMenu(true)
  } else if (ev.key === 'Tab') {
    closeMenu(false)
  } else if (ev.key === 'ArrowDown') {
    ev.preventDefault()
    activeIndex.value = findFirstEnabled(activeIndex.value + 1, 1)
    scrollActiveIntoView()
  } else if (ev.key === 'ArrowUp') {
    ev.preventDefault()
    activeIndex.value = findFirstEnabled(activeIndex.value - 1, -1)
    scrollActiveIntoView()
  } else if (ev.key === 'Home') {
    ev.preventDefault()
    activeIndex.value = findFirstEnabled(0, 1)
    scrollActiveIntoView()
  } else if (ev.key === 'End') {
    ev.preventDefault()
    activeIndex.value = findFirstEnabled(props.options.length - 1, -1)
    scrollActiveIntoView()
  } else if (ev.key === 'Enter' || ev.key === ' ') {
    ev.preventDefault()
    ev.stopPropagation()
    const opt = props.options[activeIndex.value]
    if (opt && !opt.disabled) selectOption(opt)
  }
}

function onTriggerKeyUp(ev: KeyboardEvent) {
  if (ev.key === ' ') {
    ev.preventDefault()
  }
}

function onDocumentPointerDown(ev: Event) {
  if (!open.value) return
  const target = ev.target as Node | null
  if (!target) return
  if (triggerRef.value?.contains(target) || menuRef.value?.contains(target)) return
  closeMenu(false)
}

function onWindowScroll(ev: Event) {
  if (!open.value) return
  const target = ev.target as Node | null
  if (target && menuRef.value?.contains(target)) return
  const trigger = triggerRef.value
  if (trigger) {
    const rect = trigger.getBoundingClientRect()
    if (rect.bottom < 0 || rect.top > window.innerHeight || rect.right < 0 || rect.left > window.innerWidth) {
      closeMenu(false)
      return
    }
  }
  updatePosition()
}

function bindGlobalListeners() {
  document.addEventListener('pointerdown', onDocumentPointerDown, true)
  window.addEventListener('resize', updatePosition)
  window.addEventListener('scroll', onWindowScroll, true)
}

function unbindGlobalListeners() {
  document.removeEventListener('pointerdown', onDocumentPointerDown, true)
  window.removeEventListener('resize', updatePosition)
  window.removeEventListener('scroll', onWindowScroll, true)
}

watch(open, (isOpen) => {
  if (isOpen) bindGlobalListeners()
  else unbindGlobalListeners()
})

watch(
  () => props.disabled,
  (isDisabled) => {
    if (isDisabled) closeMenu(false)
  }
)

onBeforeUnmount(() => {
  unbindGlobalListeners()
})
</script>

<template>
  <button
    ref="triggerRef"
    type="button"
    role="combobox"
    :aria-label="ariaLabel || undefined"
    :aria-expanded="open"
    :aria-controls="open ? `${uid}-listbox` : undefined"
    aria-haspopup="listbox"
    :disabled="disabled"
    :class="[
      'ui-select-trigger',
      `is-${size}`,
      { 'is-open': open, 'is-block': block, 'has-custom': Boolean($slots.trigger) },
      triggerClass
    ]"
    @click="toggleMenu"
    @keydown="onTriggerKeyDown"
    @keyup="onTriggerKeyUp"
  >
    <slot name="trigger" :selected="selectedOption" :open="open">
      <span class="ui-select-value">
        <span
          v-if="selectedOption?.dot"
          :class="['ui-select-dot', `is-${selectedOption.dot}`]"
          aria-hidden="true"
        ></span>
        <span :class="['ui-select-label', { 'is-placeholder': !selectedOption }]">
          {{ selectedOption?.label || placeholder }}
        </span>
      </span>
      <AppIcon name="chevron-down" :size="size === 'xs' ? 12 : 14" :class="['ui-select-chevron', { 'is-open': open }]" />
    </slot>
  </button>

  <Teleport to="body">
    <Transition name="ui-select-pop">
      <div
        v-if="open"
        :id="`${uid}-listbox`"
        ref="menuRef"
        role="listbox"
        :aria-label="ariaLabel || placeholder"
        :class="['ui-select-menu', { 'is-upward': openUpward }]"
        :style="menuStyle"
        @keydown="onTriggerKeyDown"
      >
        <div v-if="menuHeader" class="ui-select-menu-head">{{ menuHeader }}</div>
        <div class="ui-select-menu-list">
          <button
            v-for="(opt, idx) in options"
            :key="String(opt.value)"
            type="button"
            role="option"
            :data-opt-index="idx"
            :aria-selected="opt.value === modelValue"
            :disabled="opt.disabled"
            :class="[
              'ui-select-option',
              {
                'is-selected': opt.value === modelValue,
                'is-active': idx === activeIndex,
                'is-disabled': opt.disabled
              }
            ]"
            @mouseenter="!opt.disabled && (activeIndex = idx)"
            @click="selectOption(opt)"
          >
            <slot name="option" :option="opt" :selected="opt.value === modelValue">
              <span v-if="opt.dot" :class="['ui-select-dot', `is-${opt.dot}`]" aria-hidden="true"></span>
              <span class="ui-select-option-copy">
                <b class="ui-select-option-label">{{ opt.label }}</b>
                <small v-if="opt.sub" class="ui-select-option-sub mono">{{ opt.sub }}</small>
              </span>
              <span v-if="opt.meta" class="ui-select-option-meta mono">{{ opt.meta }}</span>
              <span class="ui-select-check" aria-hidden="true">
                <AppIcon v-if="opt.value === modelValue" name="check" :size="13" />
              </span>
            </slot>
          </button>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>
