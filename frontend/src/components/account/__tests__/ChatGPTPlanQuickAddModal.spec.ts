import { describe, expect, it, vi, beforeEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'
import ChatGPTPlanQuickAddModal from '../ChatGPTPlanQuickAddModal.vue'
import { CHATGPT_PLAN_DEFAULT_MODELS } from '@/composables/useModelWhitelist'

const { createMock, setSchedulableMock, authorizeMock } = vi.hoisted(() => ({
  createMock: vi.fn(),
  setSchedulableMock: vi.fn(),
  authorizeMock: vi.fn(),
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      create: createMock,
      setSchedulable: setSchedulableMock,
      getById: vi.fn(),
      update: vi.fn(),
      delete: vi.fn(),
    },
  },
}))

vi.mock('@/api/admin/chatgptPlan', () => ({
  authorizeChatGPTPlan: authorizeMock,
  completeChatGPTPlan: vi.fn(),
  getChatGPTPlanStatus: vi.fn().mockResolvedValue({ bound: false }),
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({ copyToClipboard: vi.fn() }),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

const BaseDialogStub = defineComponent({
  name: 'BaseDialog',
  props: { show: { type: Boolean, default: false } },
  template: '<div v-if="show"><slot /><slot name="footer" /></div>',
})

const ModelWhitelistSelectorStub = defineComponent({
  name: 'ModelWhitelistSelector',
  props: { modelValue: { type: Array, default: () => [] } },
  emits: ['update:modelValue'],
  template: `
    <div>
      <span data-testid="selected-models">{{ modelValue.join(',') }}</span>
      <button data-testid="drop-first" @click="$emit('update:modelValue', modelValue.slice(1))" />
      <button data-testid="add-custom" @click="$emit('update:modelValue', [...modelValue, 'gpt-5.6'])" />
      <button data-testid="clear" @click="$emit('update:modelValue', [])" />
    </div>
  `,
})

function mountModal() {
  return mount(ChatGPTPlanQuickAddModal, {
    props: { show: true, groups: [] },
    global: {
      stubs: { BaseDialog: BaseDialogStub, ModelWhitelistSelector: ModelWhitelistSelectorStub },
    },
  })
}

async function submit(wrapper: ReturnType<typeof mountModal>) {
  await wrapper.get('[data-testid="chatgpt-plan-quick-email"]').setValue('user@example.com')
  await wrapper.get('[data-testid="chatgpt-plan-quick-start"]').trigger('click')
  await flushPromises()
  return createMock.mock.calls[0][0]
}

describe('ChatGPTPlanQuickAddModal model whitelist', () => {
  beforeEach(() => {
    createMock.mockReset().mockResolvedValue({ id: 7 })
    setSchedulableMock.mockReset().mockResolvedValue(undefined)
    authorizeMock.mockReset().mockResolvedValue({ auth_url: 'https://auth', session_id: 's' })
  })

  it('prefills the ChatGPT plan models and sends them as an identity mapping', async () => {
    const wrapper = mountModal()
    expect(wrapper.get('[data-testid="selected-models"]').text()).toBe(CHATGPT_PLAN_DEFAULT_MODELS.join(','))

    const payload = await submit(wrapper)
    expect(payload.credentials).toEqual({
      email: 'user@example.com',
      model_mapping: Object.fromEntries(CHATGPT_PLAN_DEFAULT_MODELS.map((m) => [m, m])),
    })
  })

  it('respects added and removed models', async () => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="drop-first"]').trigger('click')
    await wrapper.get('[data-testid="add-custom"]').trigger('click')

    const payload = await submit(wrapper)
    const mapping = payload.credentials.model_mapping as Record<string, string>
    expect(mapping).not.toHaveProperty(CHATGPT_PLAN_DEFAULT_MODELS[0])
    expect(mapping['gpt-5.6']).toBe('gpt-5.6')
    expect(Object.keys(mapping)).toHaveLength(CHATGPT_PLAN_DEFAULT_MODELS.length)
  })

  it('omits model_mapping when the whitelist is cleared and re-imports defaults without duplicates', async () => {
    const wrapper = mountModal()
    await wrapper.get('[data-testid="clear"]').trigger('click')
    await wrapper.get('[data-testid="chatgpt-plan-quick-import-models"]').trigger('click')
    await wrapper.get('[data-testid="chatgpt-plan-quick-import-models"]').trigger('click')
    expect(wrapper.get('[data-testid="selected-models"]').text()).toBe(CHATGPT_PLAN_DEFAULT_MODELS.join(','))

    await wrapper.get('[data-testid="clear"]').trigger('click')
    const payload = await submit(wrapper)
    expect(payload.credentials).toEqual({ email: 'user@example.com' })
  })
})
