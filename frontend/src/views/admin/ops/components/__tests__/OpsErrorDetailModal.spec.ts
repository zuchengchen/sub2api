import { flushPromises, shallowMount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import OpsErrorDetailModal from '../OpsErrorDetailModal.vue'

const mocks = vi.hoisted(() => ({
  copyToClipboard: vi.fn(),
  showError: vi.fn(),
  getUpstreamErrorDetail: vi.fn(),
  getRequestErrorDetail: vi.fn(),
  listRequestErrorUpstreamErrors: vi.fn()
}))

vi.mock('@/api/admin/ops', () => ({
  opsAPI: {
    getRequestErrorDetail: mocks.getRequestErrorDetail,
    getUpstreamErrorDetail: mocks.getUpstreamErrorDetail,
    listRequestErrorUpstreamErrors: mocks.listRequestErrorUpstreamErrors
  }
}))

vi.mock('@/stores', () => ({
  useAppStore: () => ({ showError: mocks.showError })
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({ copyToClipboard: mocks.copyToClipboard })
}))

vi.mock('vue-i18n', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-i18n')>()
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key })
  }
})

describe('OpsErrorDetailModal', () => {
  beforeEach(() => {
    mocks.showError.mockReset()
    mocks.getUpstreamErrorDetail.mockReset()
    mocks.getRequestErrorDetail.mockReset()
    mocks.listRequestErrorUpstreamErrors.mockReset()
    mocks.listRequestErrorUpstreamErrors.mockResolvedValue({ items: [] })
  })

  function deferred() {
    let resolve!: (value: unknown) => void
    let reject!: (reason: Error) => void
    const promise = new Promise<unknown>((ok, fail) => {
      resolve = ok
      reject = fail
    })
    return { promise, resolve, reject }
  }

  function openRequest() {
    return shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 37, errorType: 'request' },
      global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, Icon: true } }
    })
  }

  it('keeps late billing and upstream records out of a different incident', async () => {
    const oldDetail = deferred()
    const oldRelated = deferred()
    mocks.getRequestErrorDetail.mockReturnValueOnce(oldDetail.promise)
      .mockResolvedValueOnce({ id: 38, request_id: 'new-request' })
    mocks.listRequestErrorUpstreamErrors.mockReturnValueOnce(oldRelated.promise)
      .mockResolvedValueOnce({ items: [{ id: 381, message: 'new correlation' }] })
    const wrapper = openRequest()
    await wrapper.setProps({ errorId: 38 })
    await flushPromises()
    expect(wrapper.text()).toContain('new-request')
    expect(wrapper.text()).toContain('new correlation')

    oldDetail.resolve({
      id: 37, request_id: 'old-request',
      upstream_errors: JSON.stringify([{ billing: {
        terminal: 'upstream_reset', usage_source: 'upstream', decision: 'metered', effective_output: false
      } }]),
      billing_checks: [{ event: 0, state: 'matched', recorded_cost: '0.1234567890' }]
    })
    oldRelated.resolve({ items: [{ id: 371, message: 'old correlation' }] })
    await flushPromises()
    expect(wrapper.text()).toContain('new-request')
    expect(wrapper.text()).toContain('new correlation')
    expect(wrapper.text()).not.toMatch(/old-request|old correlation|0\.1234567890/)
  })

  it('does not let closed requests end a new load or surface stale failures for the same ID', async () => {
    const first = deferred()
    const second = deferred()
    const related = deferred()
    mocks.getRequestErrorDetail.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    mocks.listRequestErrorUpstreamErrors.mockReturnValueOnce(related.promise)
      .mockResolvedValueOnce({ items: [{ id: 372, message: 'fresh correlation' }] })
    const wrapper = openRequest()
    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true })
    first.reject(new Error('obsolete'))
    related.reject(new Error('obsolete correlation'))
    await flushPromises()
    expect(mocks.showError).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('admin.ops.errorDetail.loading')
    second.resolve({ id: 37, request_id: 'fresh-request' })
    await flushPromises()
    expect(wrapper.text()).toContain('fresh-request')
    expect(wrapper.text()).toContain('fresh correlation')
  })

  it('reloads on a type change with an unchanged ID and resets missing selections', async () => {
    const pending = deferred()
    mocks.getRequestErrorDetail.mockReturnValueOnce(pending.promise)
    mocks.getUpstreamErrorDetail.mockResolvedValueOnce({ id: 37, request_id: 'upstream-request' })
    const wrapper = openRequest()
    await wrapper.setProps({ errorType: 'upstream' })
    await flushPromises()
    expect(mocks.getUpstreamErrorDetail).toHaveBeenCalledWith(37)
    pending.resolve({ id: 37, request_id: 'obsolete-request' })
    await flushPromises()
    expect(wrapper.text()).toContain('upstream-request')
    await wrapper.setProps({ errorId: null })
    expect(wrapper.text()).not.toContain('upstream-request')
    expect(wrapper.text()).toContain('admin.ops.errorDetail.noErrorSelected')
  })

  it('reports errors for the open detail only', async () => {
    const pending = deferred()
    mocks.getRequestErrorDetail.mockRejectedValueOnce(new Error('current')).mockReturnValueOnce(pending.promise)
    const wrapper = openRequest()
    await flushPromises()
    expect(mocks.showError).toHaveBeenCalledWith('current')
    await wrapper.setProps({ errorId: 38 })
    wrapper.unmount()
    pending.reject(new Error('unmounted'))
    await flushPromises()
    expect(mocks.showError).toHaveBeenCalledTimes(1)
  })

  it.each([
    ['absent', 'skip_estimate'],
    ['upstream', 'metered'],
    ['upstream_zero', 'skip_estimate']
  ])('shows audited overload usage %s with decision %s', async (source, decision) => {
    mocks.getRequestErrorDetail.mockResolvedValue({
      id: 1, status_code: 503, created_at: '2026-08-19T00:00:00Z',
      upstream_errors: JSON.stringify([{}, { billing: {
        terminal: 'overload', usage_source: source, decision, effective_output: false
      } }])
    })
    const wrapper = shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 1, errorType: 'request' },
      global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, Icon: true } }
    })
    await flushPromises()
    expect(wrapper.text()).toContain('admin.ops.errorDetail.overload.' + source)
    expect(wrapper.text()).toContain('admin.ops.errorDetail.overload.' + decision)
    expect(wrapper.text()).toContain('admin.ops.errorDetail.overload.empty')
  })

  it('distinguishes HTTP backoff from native bridge denial and keeps old handshake records readable', async () => {
    const states = ['unscoped', 'observed', 'cooldown_started', 'ignored']
    mocks.getRequestErrorDetail.mockResolvedValue({
      id: 1, status_code: 502, created_at: '2026-08-19T00:00:00Z',
      upstream_errors: JSON.stringify([
        ...states.map(http_backoff => ({
          ws_recovery: { cause: 'ws_edge_handshake', http_backoff, bridge_denied: 'confirmation_required' }
        })),
        { ws_recovery: { cause: 'ws_edge_handshake', http_backoff: 'unknown' } },
        { ws_recovery: { cause: 'ws_edge_handshake', bridge_denied: 'replay_unsafe' } }
      ])
    })
    const wrapper = shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 1, errorType: 'request' },
      global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, Icon: true } }
    })
    await flushPromises()
    const prefix = 'admin.ops.errorDetail.recovery.'
    for (const state of states) {
      expect(wrapper.text()).toContain(prefix + 'http_backoff_' + state)
    }
    expect(wrapper.text()).toContain(prefix + 'replay_unsafe')
    expect(wrapper.text()).not.toContain(prefix + 'confirmation_required')
    expect(wrapper.text()).not.toContain(prefix + 'http_backoff_unknown')
  })

  it('shows separate recovery, forwarding and ledger evidence for a failed turn', async () => {
    mocks.getRequestErrorDetail.mockResolvedValue({
      id: 1, status_code: 502, created_at: '2026-08-19T00:00:00Z',
      upstream_errors: JSON.stringify([null, {
        ws_recovery: { cause: 'ws_edge_cooldown', bridge_denied: 'continuation', retry_after_ms: 1234 },
        billing: {
          terminal: 'upstream_reset', usage_source: 'upstream', decision: 'metered',
          outcome: 'partial', turn: 2, attempt: 3, effective_output: false,
          usage_request_id_sha256: 'a'.repeat(64)
        }
      }]),
      billing_checks: [{ event: 1, state: 'matched', recorded_cost: '0.0012345678' }]
    })
    const wrapper = shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 1, errorType: 'request' },
      global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, Icon: true } }
    })
    await flushPromises()
    for (const key of ['recovery.ws_edge_cooldown', 'recovery.continuation', 'overload.upstream_reset', 'overload.ledger_matched', 'overload.result_partial']) {
      expect(wrapper.text()).toContain('admin.ops.errorDetail.' + key)
    }
    expect(wrapper.text()).toContain('0.0012345678')
    expect(wrapper.text()).toContain('SHA-256 ' + 'a'.repeat(64))
  })

  it('prioritizes upstream root cause and deduplicates diagnostic payloads', async () => {
    mocks.getRequestErrorDetail.mockResolvedValue({
      id: 1,
      created_at: '2026-08-19T00:00:00Z',
      phase: 'request',
      type: 'upstream_error',
      error_owner: 'provider',
      error_source: 'gateway',
      severity: 'P1',
      status_code: 502,
      upstream_status_code: 429,
      platform: 'openai',
      model: 'gpt-5.6',
      resolved: false,
      request_id: 'rid-1',
      message: 'All available accounts exhausted',
      error_body: '{"error":"same"}',
      upstream_error_message: 'provider rate limit exhausted',
      upstream_error_detail: '{"error":"same"}',
      upstream_errors: '[]',
      account_name: 'account',
      group_name: 'group',
      is_business_limited: false
    })

    const wrapper = shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 1, errorType: 'request' },
      global: {
        stubs: {
          BaseDialog: { template: '<div><slot /></div>' },
          Icon: true
        }
      }
    })
    await flushPromises()

    expect(wrapper.text()).toContain('provider rate limit exhausted')
    expect(wrapper.text()).toContain('admin.ops.errorDetail.upstreamStatus')
    expect(wrapper.text()).toContain('429')
    expect(wrapper.text()).not.toContain('admin.ops.errorDetail.overload.title')
    expect(wrapper.findAll('pre')).toHaveLength(2)
    expect(wrapper.text()).not.toContain('admin.ops.errorDetail.payloads.upstream_detail')
    expect(wrapper.find('[data-testid="error-detail-reported-headers"]').exists()).toBe(false)
  })

  it('shows the identity headers that were reported upstream and copies them', async () => {
    mocks.getRequestErrorDetail.mockResolvedValue({
      id: 2,
      created_at: '2026-11-24T00:00:00Z',
      phase: 'upstream',
      error_owner: 'provider',
      status_code: 502,
      platform: 'openai',
      request_id: 'rid-2',
      upstream_errors: JSON.stringify([
        {
          account_id: 5,
          account_name: 'relay-a',
          upstream_status_code: 400,
          reported_headers: { 'x-gateway-user-id': '7' }
        }
      ])
    })

    const wrapper = shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 2, errorType: 'request' },
      global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, Icon: true } }
    })
    await flushPromises()

    const section = wrapper.get('[data-testid="error-detail-reported-headers"]')
    expect(section.text()).toContain('relay-a')
    expect(section.text()).toContain('x-gateway-user-id')
    await section.get('button').trigger('click')
    expect(mocks.copyToClipboard).toHaveBeenCalledWith(
      'x-gateway-user-id: 7',
      'admin.ops.errorDetail.reportedHeaders.copied'
    )
  })

  it('shows the requester alongside the account for a provider 400 in request details', async () => {
    mocks.getRequestErrorDetail.mockResolvedValue({
      id: 2,
      created_at: '2026-11-20T00:00:00Z',
      phase: 'upstream',
      type: 'upstream_error',
      error_owner: 'provider',
      status_code: 400,
      upstream_status_code: 400,
      platform: 'openai',
      account_name: 'test-provider-account',
      user_id: 42,
      user_email: 'requester@example.test'
    })

    const wrapper = shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 2, errorType: 'request' },
      global: {
        stubs: {
          BaseDialog: { template: '<div><slot /></div>' },
          Icon: true
        }
      }
    })
    await flushPromises()

    expect(wrapper.text()).toContain('test-provider-account')
    expect(wrapper.text()).toContain('requester@example.test')
  })

  it('shows local request termination alongside the provider failure', async () => {
    mocks.getRequestErrorDetail.mockResolvedValue({
      id: 2, created_at: '2026-11-09T10:00:00Z', phase: 'upstream', type: 'api_error',
      status_code: 503, final_request_status: 499, upstream_status_code: 503,
      error_owner: 'provider', error_source: 'upstream_http',
      message: 'Downstream request was canceled before a response was sent',
      upstream_error_message: 'provider overloaded', error_body: '',
    })
    const wrapper = shallowMount(OpsErrorDetailModal, {
      props: { show: true, errorId: 2, errorType: 'request' },
      global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, Icon: true } },
    })
    await flushPromises()
    expect(wrapper.text()).toContain('499')
    expect(wrapper.text()).toContain('503')
    expect(wrapper.text()).toContain('provider overloaded')
    expect(wrapper.text()).toContain('Downstream request was canceled before a response was sent')
    wrapper.unmount()
  })
})
