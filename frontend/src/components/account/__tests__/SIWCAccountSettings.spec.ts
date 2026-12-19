import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { SIWCStatus } from '@/api/admin/siwc'
import type { Proxy } from '@/types'
import SIWCAccountSettings from '../SIWCAccountSettings.vue'

const mocks = vi.hoisted(() => ({
  getSIWCStatus: vi.fn(),
  startSIWCAuthorization: vi.fn(),
  completeSIWCAuthorization: vi.fn(),
  saveSIWCSettings: vi.fn(),
  revokeSIWC: vi.fn(),
  testSIWC: vi.fn()
}))
vi.mock('@/api/admin/siwc', async importOriginal => ({
  ...(await importOriginal<typeof import('@/api/admin/siwc')>()),
  ...mocks
}))
vi.mock('vue-i18n', async importOriginal => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key })
}))

const authorizationURL = 'https://auth.openai.com/api/accounts/authorize?state=example'
const callback = 'http://127.0.0.1:1455/auth/callback?code=example'
const status: SIWCStatus = { bound: false, enabled: true, protocol: 'codex', proxy_ids: [] }
const proxies: Proxy[] = [
  { id: 7, name: 'A', protocol: 'http', host: 'proxy-a.test', port: 8080, username: null, status: 'active' },
  { id: 9, name: 'B', protocol: 'http', host: 'proxy-b.test', port: 8080, username: null, status: 'active' }
]
const mountSettings = () => mount(SIWCAccountSettings, {
  props: { accountId: 42, proxies },
  global: {
    stubs: {
      ConfirmDialog: {
        props: ['show'],
        emits: ['confirm'],
        template: '<button v-if="show" data-testid="confirm" @click="$emit(\'confirm\')">Confirm</button>'
      }
    }
  }
})

describe('SIWC account settings', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    mocks.getSIWCStatus.mockResolvedValue(status)
    mocks.startSIWCAuthorization.mockResolvedValue(authorizationURL)
    mocks.completeSIWCAuthorization.mockResolvedValue({ ...status, bound: true })
  })
  afterEach(() => vi.unstubAllGlobals())

  it('hides SIWC configuration when access is unavailable', async () => {
    mocks.getSIWCStatus.mockRejectedValue({ status: 404 })
    const wrapper = mountSettings()
    await flushPromises()
    expect(mocks.getSIWCStatus).toHaveBeenCalledOnce()
    expect(wrapper.find('[data-testid="siwc-settings"]').exists()).toBe(false)
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
  })

  it('keeps Codex selected after binding and saves the draft only when the host form submits', async () => {
    mocks.saveSIWCSettings.mockResolvedValue({ ...status, bound: true, protocol: 'siwc', proxy_ids: [7, 9] })
    const wrapper = mountSettings()
    await flushPromises()
    const protocol = wrapper.get<HTMLSelectElement>('[data-testid="siwc-protocol"]')
    expect(protocol.get('option[value="siwc"]').attributes('disabled')).toBeDefined()

    await wrapper.get('[data-testid="siwc-start"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="siwc-open"]').attributes('href')).toBe(authorizationURL)
    await wrapper.get('[data-testid="siwc-callback"]').setValue(callback)
    await wrapper.get('[data-testid="siwc-complete"]').trigger('click')
    await flushPromises()
    expect(mocks.completeSIWCAuthorization).toHaveBeenCalledWith(42, callback, expect.any(AbortSignal))
    expect(wrapper.find('[data-testid="siwc-callback"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="siwc-binding-status"]').text()).toBe('admin.accounts.siwc.bound')
    expect(protocol.element.value).toBe('codex')
    expect(mocks.saveSIWCSettings).not.toHaveBeenCalled()

    await protocol.setValue('siwc')
    for (const input of wrapper.findAll('input[type="checkbox"]')) {
      await input.setValue(true)
    }
    expect(wrapper.find('[data-testid="siwc-save"]').exists()).toBe(false)
    await expect(wrapper.vm.saveForAccount(42)).resolves.toBe(true)
    expect(mocks.saveSIWCSettings).toHaveBeenCalledWith(42, {
      protocol: 'siwc', proxy_ids: [7, 9]
    }, expect.any(AbortSignal))
    expect(wrapper.find('[data-testid="siwc-test"]').exists()).toBe(true)
  })

  it('offers a selectable link and confirms copying only after the clipboard succeeds', async () => {
    let finishCopy!: () => void
    const writeText = vi.fn(() => new Promise<void>(resolve => { finishCopy = resolve }))
    vi.stubGlobal('navigator', { clipboard: { writeText } })
    const wrapper = mountSettings()
    await flushPromises()
    await wrapper.get('[data-testid="siwc-start"]').trigger('click')
    await flushPromises()

    const link = wrapper.get<HTMLInputElement>('[data-testid="siwc-authorization-url"]')
    expect(link.element.value).toBe(authorizationURL)
    expect(link.element.readOnly).toBe(true)
    const copy = wrapper.get('[data-testid="siwc-copy"]')
    await copy.trigger('click')
    expect(writeText).toHaveBeenCalledWith(authorizationURL)
    expect(wrapper.find('[data-testid="siwc-copy-feedback"]').exists()).toBe(false)
    finishCopy()
    await flushPromises()
    expect(wrapper.get('[data-testid="siwc-copy-feedback"]').text()).toBe('admin.accounts.siwc.linkCopied')

    writeText.mockRejectedValueOnce(new Error('clipboard permission denied'))
    await copy.trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="siwc-copy-feedback"]').text()).toBe('admin.accounts.siwc.copyManually')
    expect(link.element.value).toBe(authorizationURL)
  })

  it('clears the authorization link and unsubmitted callback when the account changes', async () => {
    const wrapper = mountSettings()
    await flushPromises()
    await wrapper.get('[data-testid="siwc-start"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="siwc-callback"]').setValue(callback)
    await wrapper.setProps({ accountId: 51 })
    await flushPromises()
    expect(mocks.getSIWCStatus).toHaveBeenLastCalledWith(51, expect.any(AbortSignal))
    expect(wrapper.find('[data-testid="siwc-callback"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="siwc-authorization-url"]').exists()).toBe(false)
    expect(mocks.completeSIWCAuthorization).not.toHaveBeenCalled()
    await expect(wrapper.vm.saveForAccount(42)).resolves.toBe(false)
  })

  it('confirms a timed-out settings write if the reloaded protocol matches', async () => {
    mocks.getSIWCStatus.mockResolvedValueOnce({ ...status, bound: true })
      .mockResolvedValueOnce({ ...status, bound: true, protocol: 'siwc' })
    mocks.saveSIWCSettings.mockRejectedValueOnce(new Error('response lost'))
    const wrapper = mountSettings()
    await flushPromises()
    await wrapper.get('[data-testid="siwc-protocol"]').setValue('siwc')
    await expect(wrapper.vm.saveForAccount(42)).resolves.toBe(true)
    await flushPromises()
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="siwc-test"]').exists()).toBe(true)
  })

  it('rejects an authorization link from a different origin', async () => {
    mocks.startSIWCAuthorization.mockResolvedValue('https://auth.openai.com.example.test/api/accounts/authorize')
    const wrapper = mountSettings()
    await flushPromises()
    await wrapper.get('[data-testid="siwc-start"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="siwc-open"]').exists()).toBe(false)
    expect(wrapper.get('[role="alert"]').text()).toBe('admin.accounts.siwc.startFailed')
  })

  it('requires confirmation to revoke and reflects fallback to Codex after local removal', async () => {
    mocks.getSIWCStatus.mockResolvedValue({ ...status, bound: true, protocol: 'siwc' })
    mocks.revokeSIWC.mockResolvedValue({ ...status, remote_revocation_confirmed: false })
    const wrapper = mountSettings()
    await flushPromises()
    await wrapper.get('[data-testid="siwc-revoke"]').trigger('click')
    expect(mocks.revokeSIWC).not.toHaveBeenCalled()
    await wrapper.get('[data-testid="confirm"]').trigger('click')
    await flushPromises()
    expect(mocks.revokeSIWC).toHaveBeenCalledWith(42, expect.any(AbortSignal))
    expect(wrapper.get<HTMLSelectElement>('[data-testid="siwc-protocol"]').element.value).toBe('codex')
    expect(wrapper.find('[data-testid="siwc-test"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('admin.accounts.siwc.localRevocation')
  })

  it('displays a completed Tibo result and disables the probe after unsaved edits', async () => {
    mocks.getSIWCStatus.mockResolvedValue({ ...status, bound: true, protocol: 'siwc' })
    mocks.testSIWC.mockResolvedValue('True')
    const wrapper = mountSettings()
    await flushPromises()
    await wrapper.get('[data-testid="siwc-test"]').trigger('click')
    await flushPromises()
    expect(mocks.testSIWC).toHaveBeenCalledWith(42, expect.any(AbortSignal))
    expect(wrapper.find('[data-testid="siwc-test-result"]').exists()).toBe(true)
    await wrapper.get('[data-testid="siwc-protocol"]').setValue('codex')
    expect(wrapper.get('[data-testid="siwc-test"]').attributes('disabled')).toBeDefined()
  })
})
