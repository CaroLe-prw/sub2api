<template>
  <BaseDialog :show="show" :title="t('chatgptPlanQuick.title')" width="normal" @close="close">
    <div class="space-y-4" data-testid="chatgpt-plan-quick-add">
      <p class="input-hint">{{ t('chatgptPlanQuick.intro') }}</p>

      <template v-if="step === 'form'">
        <div>
          <label class="input-label" for="chatgpt-plan-quick-email">{{ t('chatgptPlanQuick.email') }}</label>
          <input
            id="chatgpt-plan-quick-email"
            v-model.trim="email"
            type="email"
            class="input"
            autocomplete="off"
            spellcheck="false"
            placeholder="name@example.com"
            data-testid="chatgpt-plan-quick-email"
          />
          <p class="input-hint">{{ t('chatgptPlanQuick.emailHint') }}</p>
        </div>
        <div>
          <label class="input-label">{{ t('chatgptPlanQuick.groups') }}</label>
          <div v-if="openaiGroups.length" class="flex flex-wrap gap-2">
            <label
              v-for="g in openaiGroups"
              :key="g.id"
              class="inline-flex items-center gap-1.5 rounded border border-gray-200 px-2 py-1 text-sm dark:border-dark-600"
            >
              <input v-model="groupIds" type="checkbox" :value="g.id" />
              <span>{{ g.name }}</span>
            </label>
          </div>
          <p v-else class="input-hint">{{ t('chatgptPlanQuick.noGroups') }}</p>
        </div>
        <div>
          <label class="input-label" for="chatgpt-plan-quick-concurrency">{{ t('chatgptPlanQuick.concurrency') }}</label>
          <input
            id="chatgpt-plan-quick-concurrency"
            v-model.number="concurrency"
            type="number"
            min="1"
            class="input w-32"
          />
        </div>
        <div>
          <label class="input-label" for="chatgpt-plan-quick-rate-multiplier">{{ t('chatgptPlanQuick.billingRateMultiplier') }}</label>
          <input
            id="chatgpt-plan-quick-rate-multiplier"
            v-model.number="rateMultiplier"
            type="number"
            min="0"
            step="any"
            class="input w-32"
            data-testid="chatgpt-plan-quick-rate-multiplier"
          />
          <p class="input-hint">{{ t('chatgptPlanQuick.billingRateMultiplierHint') }}</p>
        </div>
        <div data-testid="chatgpt-plan-quick-models">
          <div class="mb-1 flex items-center justify-between gap-2">
            <label class="input-label mb-0">{{ t('chatgptPlanQuick.models') }}</label>
            <button
              type="button"
              class="btn btn-secondary btn-sm"
              data-testid="chatgpt-plan-quick-import-models"
              @click="importDefaultModels"
            >
              {{ t('chatgptPlanQuick.importModels') }}
            </button>
          </div>
          <ModelWhitelistSelector v-model="allowedModels" platform="openai" :show-sync-button="false" />
          <p class="input-hint">
            {{ allowedModels.length ? t('chatgptPlanQuick.modelsHint', { count: allowedModels.length }) : t('chatgptPlanQuick.modelsEmptyHint') }}
          </p>
        </div>
        <div>
          <label class="input-label" for="chatgpt-plan-quick-ws-mode">{{ t('chatgptPlanQuick.wsMode') }}</label>
          <select id="chatgpt-plan-quick-ws-mode" v-model="wsMode" class="input" data-testid="chatgpt-plan-quick-ws-mode">
            <option value="off">{{ t('chatgptPlanQuick.wsModeOff') }}</option>
            <option value="ctx_pool">{{ t('chatgptPlanQuick.wsModeCtxPool') }}</option>
            <option value="passthrough">{{ t('chatgptPlanQuick.wsModePassthrough') }}</option>
            <option value="http_bridge">{{ t('chatgptPlanQuick.wsModeHttpBridge') }}</option>
          </select>
        </div>
        <div>
          <label class="input-label" for="chatgpt-plan-quick-fingerprint-mode">{{ t('chatgptPlanQuick.codexFingerprintMode') }}</label>
          <select id="chatgpt-plan-quick-fingerprint-mode" v-model="fingerprintMode" class="input" data-testid="chatgpt-plan-quick-fingerprint-mode">
            <option value="off">{{ t('chatgptPlanQuick.codexFingerprintOff') }}</option>
            <option value="device">{{ t('chatgptPlanQuick.codexFingerprintDevice') }}</option>
            <option value="session">{{ t('chatgptPlanQuick.codexFingerprintSession') }}</option>
            <option value="full">{{ t('chatgptPlanQuick.codexFingerprintFull') }}</option>
          </select>
        </div>
      </template>

      <template v-else-if="step === 'authorize' && authorization">
        <p class="text-sm">{{ t('chatgptPlanQuick.loginAs', { email }) }}</p>
        <div class="flex flex-wrap gap-2">
          <a
            class="btn btn-primary btn-sm"
            :href="authorization.auth_url"
            target="_blank"
            rel="noopener noreferrer"
            data-testid="chatgpt-plan-quick-open"
          >{{ t('chatgptPlan.continue') }}</a>
          <button type="button" class="btn btn-secondary btn-sm" @click="copyLink">{{ t('chatgptPlan.copyLink') }}</button>
        </div>
        <textarea
          class="input w-full break-all font-mono text-xs"
          :value="authorization.auth_url"
          readonly
          rows="4"
          spellcheck="false"
          data-testid="chatgpt-plan-quick-url"
          @focus="($event.target as HTMLTextAreaElement).select()"
        />
        <p class="input-hint">{{ t('chatgptPlan.callbackHint') }}</p>
        <label class="input-label" for="chatgpt-plan-quick-callback">{{ t('chatgptPlan.callback') }}</label>
        <input
          id="chatgpt-plan-quick-callback"
          v-model.trim="callback"
          class="input"
          autocomplete="off"
          spellcheck="false"
          placeholder="http://127.0.0.1:1455/auth/callback?code=..."
          data-testid="chatgpt-plan-quick-callback"
        />
      </template>

      <template v-else-if="step === 'done'">
        <p class="text-sm text-emerald-700 dark:text-emerald-300" role="status" data-testid="chatgpt-plan-quick-done">
          {{ t('chatgptPlanQuick.done', { email, id: accountId }) }}
        </p>
      </template>

      <p v-if="error" role="alert" class="text-sm text-red-600">{{ error }}</p>
    </div>

    <template #footer>
      <div class="flex justify-end gap-2">
        <button type="button" class="btn btn-secondary" :disabled="busy" @click="close">
          {{ step === 'done' ? t('chatgptPlanQuick.closeDone') : t('chatgptPlanQuick.cancel') }}
        </button>
        <button
          v-if="step === 'form'"
          type="button"
          class="btn btn-primary"
          :disabled="busy || !validEmail"
          data-testid="chatgpt-plan-quick-start"
          @click="start"
        >
          {{ busy ? t('chatgptPlanQuick.working') : t('chatgptPlanQuick.start') }}
        </button>
        <button
          v-if="step === 'authorize'"
          type="button"
          class="btn btn-primary"
          :disabled="busy || !callback"
          data-testid="chatgpt-plan-quick-finish"
          @click="finish"
        >
          {{ busy ? t('chatgptPlanQuick.working') : t('chatgptPlan.complete') }}
        </button>
        <button v-if="step === 'done'" type="button" class="btn btn-primary" :disabled="busy" @click="reset">
          {{ t('chatgptPlanQuick.addAnother') }}
        </button>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import ModelWhitelistSelector from '@/components/account/ModelWhitelistSelector.vue'
import { CHATGPT_PLAN_DEFAULT_MODELS, buildModelMappingObject } from '@/composables/useModelWhitelist'
import { useClipboard } from '@/composables/useClipboard'
import { adminAPI } from '@/api/admin'
import {
  authorizeChatGPTPlan,
  completeChatGPTPlan,
  getChatGPTPlanStatus,
  type ChatGPTPlanAuthorization,
} from '@/api/admin/chatgptPlan'
import type { AdminGroup } from '@/types'

const OPENAI_SIWC_EXTRA_KEY = 'openai_siwc'

const props = defineProps<{ show: boolean; groups: AdminGroup[] }>()
const emit = defineEmits<{ close: []; created: [] }>()
const { t } = useI18n()
const { copyToClipboard } = useClipboard()

type Step = 'form' | 'authorize' | 'done'
const step = ref<Step>('form')
const email = ref('')
const groupIds = ref<number[]>([])
const concurrency = ref(40)
const rateMultiplier = ref(0.04)
const allowedModels = ref<string[]>([...CHATGPT_PLAN_DEFAULT_MODELS])
type WSMode = 'off' | 'ctx_pool' | 'passthrough' | 'http_bridge'
type FingerprintMode = 'off' | 'device' | 'session' | 'full'
const wsMode = ref<WSMode>('ctx_pool')
const fingerprintMode = ref<FingerprintMode>('full')
const accountId = ref<number | null>(null)
const authorization = ref<ChatGPTPlanAuthorization | null>(null)
const callback = ref('')
const busy = ref(false)
const error = ref('')

const openaiGroups = computed(() => (props.groups || []).filter((g) => g.platform === 'openai'))
const validEmail = computed(() => /^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email.value))

function message(cause: unknown): string {
  const failure = cause as { message?: string; response?: { data?: { message?: string } } }
  return failure?.response?.data?.message || failure?.message || t('chatgptPlan.failed')
}

function reset() {
  step.value = 'form'
  email.value = ''
  groupIds.value = []
  concurrency.value = 40
  rateMultiplier.value = 0.04
  allowedModels.value = [...CHATGPT_PLAN_DEFAULT_MODELS]
  wsMode.value = 'ctx_pool'
  fingerprintMode.value = 'full'
  callback.value = ''
  accountId.value = null
  authorization.value = null
  error.value = ''
}

function importDefaultModels() {
  const merged = [...allowedModels.value]
  for (const model of CHATGPT_PLAN_DEFAULT_MODELS) {
    if (!merged.includes(model)) merged.push(model)
  }
  allowedModels.value = merged
}

watch(
  () => props.show,
  (open) => {
    if (open) reset()
  },
)

async function start() {
  if (busy.value || !validEmail.value) return
  busy.value = true
  error.value = ''
  try {
    const modelMapping = buildModelMappingObject('whitelist', allowedModels.value, [])
    const account = await adminAPI.accounts.create({
      name: `${email.value} (ChatGPT Plan)`,
      platform: 'openai',
      type: 'oauth',
      credentials: { email: email.value, ...(modelMapping ? { model_mapping: modelMapping } : {}) },
      concurrency: Math.max(1, concurrency.value || 1),
      priority: 1,
      rate_multiplier: Math.max(0, Number.isFinite(rateMultiplier.value) ? rateMultiplier.value : 0.04),
      extra: {
        openai_oauth_responses_websockets_v2_mode: wsMode.value,
        openai_oauth_responses_websockets_v2_enabled: wsMode.value !== 'off',
        codex_fingerprint_mode: fingerprintMode.value,
      },
      ...(groupIds.value.length ? { group_ids: groupIds.value } : {}),
    })
    accountId.value = account.id
    await adminAPI.accounts.setSchedulable(account.id, false)
    const auth = await authorizeChatGPTPlan(account.id)
    if (!auth?.auth_url || !auth?.session_id) throw new Error(t('chatgptPlan.invalidAuthorization'))
    authorization.value = auth
    step.value = 'authorize'
  } catch (cause) {
    error.value = message(cause)
    await discardUnbound()
  } finally {
    busy.value = false
  }
}

async function finish() {
  if (busy.value || !accountId.value || !authorization.value || !callback.value) return
  busy.value = true
  error.value = ''
  const id = accountId.value
  try {
    await completeChatGPTPlan(id, authorization.value.session_id, callback.value)
    const account = await adminAPI.accounts.getById(id)
    const extra = { ...((account.extra as Record<string, unknown>) || {}), [OPENAI_SIWC_EXTRA_KEY]: true }
    await adminAPI.accounts.update(id, { extra })
    await adminAPI.accounts.setSchedulable(id, true)
    const status = await getChatGPTPlanStatus(id)
    if (!status.bound) throw new Error(t('chatgptPlan.unbound'))
    step.value = 'done'
    emit('created')
  } catch (cause) {
    error.value = message(cause)
  } finally {
    busy.value = false
  }
}

async function copyLink() {
  if (authorization.value) await copyToClipboard(authorization.value.auth_url)
}

async function discardUnbound() {
  const id = accountId.value
  if (!id) return
  try {
    const status = await getChatGPTPlanStatus(id)
    if (!status.bound) {
      await adminAPI.accounts.delete(id)
      accountId.value = null
    }
  } catch {
    return
  }
}

async function close() {
  if (busy.value) return
  if (step.value === 'authorize') await discardUnbound()
  emit('close')
}
</script>
