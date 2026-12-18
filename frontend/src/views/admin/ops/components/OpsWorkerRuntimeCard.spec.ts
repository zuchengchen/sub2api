import { mount } from '@vue/test-utils'
import { describe, expect, it, vi } from 'vitest'
import OpsWorkerRuntimeCard from './OpsWorkerRuntimeCard.vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key }),
}))

describe('OpsWorkerRuntimeCard', () => {
  it('renders registered worker names from process-local status', () => {
    const wrapper = mount(OpsWorkerRuntimeCard, {
      props: {
        loading: false,
        status: {
          scope: 'process',
          workers: [
            { Descriptor: { Name: 'account-expiry', Kind: 'periodic' }, Lifecycle: { State: 'running', UpdatedAt: '2026-09-16T00:00:00Z' } },
          ],
        },
      },
    })
    expect(wrapper.text()).toContain('account-expiry')
    expect(wrapper.text()).toContain('admin.ops.workerRuntime.title')
    expect(wrapper.find('details').exists()).toBe(false)
    expect(wrapper.text()).toContain('admin.ops.wsPool.unavailable')
  })

  it('shows process counters separately from request counts and retains zeroes', () => {
    const wrapper = mount(OpsWorkerRuntimeCard, {
      props: {
        status: {
          scope: 'process', workers: [],
          openai_ws: {
            dial: 120, reused: 98, forbidden: 24, backoff: 4, probe: 2,
            bridge_attempt: 10, bridge_success: 8, bridge_failure: 2, terminal_edge: 0,
            output_turns: 9, first_output_ms: 810,
          },
        },
      },
    })
    expect(wrapper.get('details').text()).toContain('admin.ops.wsRecovery.scope')
    expect(wrapper.text()).toContain('admin.ops.wsPool.unavailable')
    expect(wrapper.findAll('dd').map((d) => d.text())).toEqual(['120', '98', '24', '4', '2', '10', '8', '2', '0', '9', '810'])
  })
})
