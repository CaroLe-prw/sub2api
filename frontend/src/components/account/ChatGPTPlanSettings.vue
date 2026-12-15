<template>
  <section class="space-y-3 rounded-lg border border-gray-200 p-3 dark:border-dark-600" data-testid="chatgpt-plan-settings">
    <label class="input-label" :for="`chatgpt-plan-protocol-${accountId}`">{{ t('chatgptPlan.protocol') }}</label>
    <select
      :id="`chatgpt-plan-protocol-${accountId}`"
      class="input"
      :value="enabled ? 'chatgpt_plan' : 'codex'"
      :disabled="busy"
      data-testid="chatgpt-plan-protocol"
      @change="emit('update:enabled', ($event.target as HTMLSelectElement).value === 'chatgpt_plan')"
    >
      <option value="codex">{{ t('chatgptPlan.codex') }}</option>
      <option value="chatgpt_plan" :disabled="!loaded || !status?.bound">{{ t('chatgptPlan.chatgptPlan') }}</option>
    </select>
    <p class="input-hint">{{ t('chatgptPlan.protocolHint') }}</p>
    <p class="input-hint">{{ t('chatgptPlan.proxyHint') }}</p>
    <p role="status" class="text-sm" data-testid="chatgpt-plan-status">
      {{ t(status?.bound ? 'chatgptPlan.bound' : 'chatgptPlan.unbound') }}
    </p>
    <p v-if="status?.needs_reauth" class="text-sm text-amber-700 dark:text-amber-300" data-testid="chatgpt-plan-needs-reauth">
      {{ t('chatgptPlan.needsReauth') }}
    </p>
    <div class="flex flex-wrap gap-2">
      <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" data-testid="chatgpt-plan-browser" @click="browser">
        {{ t('chatgptPlan.browser') }}
      </button>
      <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="refresh">
        {{ t('chatgptPlan.refresh') }}
      </button>
    </div>
    <p class="input-hint">{{ t('chatgptPlan.loginHint') }}</p>
    <div v-if="authorization" class="space-y-2" data-testid="chatgpt-plan-browser-flow">
      <div class="flex flex-wrap gap-2">
        <a
          class="btn btn-primary btn-sm"
          :href="authorization.auth_url"
          target="_blank"
          rel="noopener noreferrer"
          data-testid="chatgpt-plan-open"
        >{{ t('chatgptPlan.continue') }}</a>
        <button type="button" class="btn btn-secondary btn-sm" data-testid="chatgpt-plan-copy" @click="copyAuthorization">
          {{ t('chatgptPlan.copyLink') }}
        </button>
      </div>
      <label :for="`chatgpt-plan-auth-url-${accountId}`" class="input-label">{{ t('chatgptPlan.authLink') }}</label>
      <textarea
        :id="`chatgpt-plan-auth-url-${accountId}`"
        class="input w-full break-all font-mono text-xs"
        :value="authorization.auth_url"
        readonly
        rows="4"
        spellcheck="false"
        data-testid="chatgpt-plan-auth-url"
        @focus="($event.target as HTMLTextAreaElement).select()"
      />
      <p class="input-hint">{{ t('chatgptPlan.authLinkHint') }}</p>
      <p class="input-hint">{{ t('chatgptPlan.callbackHint') }}</p>
      <label :for="`chatgpt-plan-callback-${accountId}`" class="input-label">{{ t('chatgptPlan.callback') }}</label>
      <input
        :id="`chatgpt-plan-callback-${accountId}`"
        v-model="callback"
        class="input"
        autocomplete="off"
        spellcheck="false"
        placeholder="http://127.0.0.1:1455/auth/callback?code=..."
        data-testid="chatgpt-plan-callback"
      />
      <button
        type="button"
        class="btn btn-secondary btn-sm"
        :disabled="busy || !callback.trim()"
        data-testid="chatgpt-plan-complete"
        @click="complete"
      >
        {{ t('chatgptPlan.complete') }}
      </button>
    </div>
    <p v-if="error" role="alert" class="text-sm text-red-600">{{ error }}</p>
  </section>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useClipboard } from '@/composables/useClipboard'
import {
  authorizeChatGPTPlan,
  completeChatGPTPlan,
  getChatGPTPlanStatus,
  type ChatGPTPlanAuthorization,
  type ChatGPTPlanStatus,
} from '@/api/admin/chatgptPlan'

const props = defineProps<{ accountId: number; enabled: boolean; active: boolean }>()
const emit = defineEmits<{ 'update:enabled': [boolean] }>()
const { t } = useI18n()
const { copyToClipboard } = useClipboard()
const status = ref<ChatGPTPlanStatus | null>(null)
const authorization = ref<ChatGPTPlanAuthorization | null>(null)
const callback = ref('')
const busy = ref(false)
const loaded = ref(false)
const error = ref('')
let generation = 0

function message(cause: unknown): string {
  const failure = cause as { message?: string; response?: { data?: { message?: string } } }
  return failure?.response?.data?.message || failure?.message || t('chatgptPlan.failed')
}

async function refresh() {
  const current = generation
  const id = props.accountId
  try {
    const next = await getChatGPTPlanStatus(id)
    if (current !== generation || !props.active) return
    status.value = next
    loaded.value = true
    error.value = ''
  } catch (cause) {
    if (current === generation) error.value = message(cause)
  }
}

async function run(action: (id: number, current: number) => Promise<void>) {
  if (busy.value) return
  const current = generation
  busy.value = true
  error.value = ''
  try {
    await action(props.accountId, current)
  } catch (cause) {
    if (current === generation) error.value = message(cause)
  } finally {
    if (current === generation) busy.value = false
  }
}

function browser() {
  return run(async (id, current) => {
    authorization.value = null
    callback.value = ''
    const result = await authorizeChatGPTPlan(id)
    if (current !== generation) return
    let url: URL
    try {
      url = new URL(result.auth_url)
    } catch {
      throw new Error(t('chatgptPlan.invalidAuthorization'))
    }
    if (
      url.origin !== 'https://auth.openai.com' ||
      url.pathname !== '/api/accounts/authorize' ||
      url.username ||
      url.password ||
      url.hash ||
      !result.session_id?.trim()
    ) {
      throw new Error(t('chatgptPlan.invalidAuthorization'))
    }
    authorization.value = result
  })
}

async function copyAuthorization() {
  if (!authorization.value) return
  const current = generation
  const copied = await copyToClipboard(authorization.value.auth_url)
  if (current === generation) error.value = copied ? '' : t('chatgptPlan.copyFailed')
}

function complete() {
  if (!authorization.value) return
  const session = authorization.value.session_id
  const callbackURL = callback.value.trim()
  return run(async (id, current) => {
    await completeChatGPTPlan(id, session, callbackURL)
    if (current !== generation) return
    authorization.value = null
    callback.value = ''
    await refresh()
  })
}

watch(
  () => [props.accountId, props.active] as const,
  () => {
    generation++
    authorization.value = null
    callback.value = ''
    status.value = null
    loaded.value = false
    busy.value = false
    error.value = ''
    if (props.active) void refresh()
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  generation++
})
</script>
