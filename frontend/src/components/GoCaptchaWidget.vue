<template>
  <BaseDialog
    :show="visible"
    :title="t('auth.goCaptcha.title')"
    width="narrow"
    panel-class="go-captcha-dialog"
    @close="reset"
  >
    <template #header="{ titleId }">
      <div class="flex items-center gap-2.5">
        <span class="flex h-8 w-8 items-center justify-center rounded-lg bg-primary-50 text-primary-600 dark:bg-primary-500/10 dark:text-primary-400" aria-hidden="true">
          <Icon name="shield" size="sm" />
        </span>
        <h3 :id="titleId" class="text-base font-semibold text-gray-900 dark:text-white">{{ t('auth.goCaptcha.title') }}</h3>
      </div>
    </template>
    <div ref="container" class="flex w-full flex-col items-center gap-4" :aria-busy="loading || checking">
      <p v-if="loading" role="status" class="flex min-h-[292px] w-full items-center justify-center gap-2 rounded-xl bg-gray-50 text-sm text-gray-500 dark:bg-dark-900/50 dark:text-dark-400">
        <Icon name="refresh" size="sm" class="animate-spin motion-reduce:animate-none" aria-hidden="true" />
        {{ t('auth.goCaptcha.loading') }}
      </p>
      <div v-if="challenge && !loading" :class="{ 'pointer-events-none opacity-60': checking }">
        <p class="mb-3 text-sm text-gray-500 dark:text-dark-400">{{ t('auth.goCaptcha.slide') }}</p>
        <Slide
          :key="challenge.id"
          :config="{
            width: challenge.width * scale,
            height: challenge.height * scale,
            horizontalPadding: 0,
            verticalPadding: 0,
            showTheme: false,
            title: t('auth.goCaptcha.slide')
          }"
          :data="{
            image: challenge.image,
            thumb: challenge.thumb,
            thumbX: challenge.thumb_x * scale,
            thumbY: challenge.thumb_y * scale,
            thumbWidth: challenge.thumb_width * scale,
            thumbHeight: challenge.thumb_height * scale
          }"
          :events="{ confirm: confirmAnswer, refresh: refresh, close: reset }"
        />
      </div>
      <p v-if="error" role="alert" class="w-full rounded-lg bg-red-50 px-3 py-2 text-sm text-red-600 dark:bg-red-500/10 dark:text-red-400">{{ error }}</p>
      <button type="button" class="inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium text-gray-500 transition-colors hover:bg-primary-50 hover:text-primary-600 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary-500/40 disabled:cursor-wait disabled:opacity-50 dark:text-dark-400 dark:hover:bg-primary-500/10 dark:hover:text-primary-400" :disabled="loading || checking" @click="refresh">
        <Icon name="refresh" size="sm" aria-hidden="true" />
        {{ t('auth.goCaptcha.retry') }}
      </button>
    </div>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef } from 'vue'
import { useElementSize } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import { Slide } from 'go-captcha-vue'
import 'go-captcha-vue/dist/style.css'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Icon from '@/components/icons/Icon.vue'
import { createGoCaptchaChallenge, checkGoCaptchaChallenge, type GoCaptchaChallenge } from '@/api/goCaptcha'

const { t } = useI18n()
const visible = ref(false)
const loading = ref(false)
const checking = ref(false)
const error = ref('')
const challenge = shallowRef<GoCaptchaChallenge | null>(null)
const container = ref<HTMLElement | null>(null)
const { width } = useElementSize(container)
const scale = computed(() => challenge.value && width.value > 0 ? Math.min(1, width.value / challenge.value.width) : 1)
let pending: Promise<string | null> | null = null
let resolvePending: ((token: string | null) => void) | null = null
let request: AbortController | null = null
let generation = 0

async function refresh(): Promise<void> {
  if (!visible.value) return
  const current = ++generation
  request?.abort()
  request = new AbortController()
  loading.value = true
  checking.value = false
  challenge.value = null
  try {
    const data = await createGoCaptchaChallenge(request.signal)
    if (current === generation) challenge.value = data
  } catch {
    if (current === generation) error.value = t('auth.goCaptcha.unavailable')
  } finally {
    if (current === generation) loading.value = false
  }
}

async function confirmAnswer(point: { x: number; y: number }): Promise<void> {
  if (!challenge.value || checking.value || loading.value) return
  const current = generation
  checking.value = true
  error.value = ''
  request?.abort()
  request = new AbortController()
  try {
    const token = await checkGoCaptchaChallenge(challenge.value.id, {
      x: point.x / scale.value, y: point.y / scale.value
    }, request.signal)
    if (current === generation) finish(token)
  } catch {
    if (current !== generation) return
    error.value = t('auth.goCaptcha.failed')
    await refresh()
  } finally {
    if (current === generation) checking.value = false
  }
}

function finish(token: string | null): void {
  ++generation
  request?.abort()
  request = null
  visible.value = false
  loading.value = false
  checking.value = false
  challenge.value = null
  const resolve = resolvePending
  resolvePending = null
  pending = null
  resolve?.(token)
}

function verify(): Promise<string | null> {
  if (pending) return pending
  pending = new Promise((resolve) => { resolvePending = resolve })
  visible.value = true
  error.value = ''
  void refresh()
  return pending
}

function reset(): void { finish(null) }
onBeforeUnmount(reset)
defineExpose({ verify, reset })
</script>

<style>
.go-captcha-dialog.modal-content {
  max-width: 350px;
}

.go-captcha-dialog .modal-header {
  padding: 16px 24px 12px;
  border-bottom: 0;
}

.go-captcha-dialog .modal-body {
  padding: 4px 24px 18px;
}

.go-captcha-dialog .go-captcha {
  --go-captcha-theme-drag-bg-color: theme('colors.primary.600');
  --go-captcha-theme-btn-disabled-color: theme('colors.primary.300');
  --go-captcha-theme-loading-icon-color: theme('colors.primary.500');
}

.go-captcha-dialog .gc-header {
  display: none;
}

.go-captcha-dialog .gc-body {
  margin-top: 0;
  border-radius: 10px;
}

.go-captcha-dialog .gc-footer {
  height: 58px;
  padding-top: 14px;
}

.go-captcha-dialog .gc-drag-line {
  @apply border border-gray-200 bg-gray-100 dark:border-dark-600 dark:bg-dark-700;
  height: 40px;
  margin-top: -20px;
  border-radius: 10px;
}

.go-captcha-dialog .gc-drag-block {
  width: 48px;
  height: 40px;
  border-radius: 9px;
  box-shadow: 0 2px 5px rgb(13 148 136 / 16%);
  transition: background-color 150ms, box-shadow 150ms;
}

.go-captcha-dialog .gc-drag-block:hover {
  background-color: theme('colors.primary.700');
  box-shadow: 0 3px 8px rgb(13 148 136 / 24%);
}

.go-captcha-dialog .gc-drag-block:active {
  cursor: grabbing;
}
</style>
