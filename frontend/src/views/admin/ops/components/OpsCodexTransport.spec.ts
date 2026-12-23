import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { createI18n } from 'vue-i18n'
import type { OpsCodexTransportStatus } from '@/api/admin/ops'
import en from '@/i18n/locales/en/admin/ops'
import zh from '@/i18n/locales/zh/admin/ops'
import OpsWorkerRuntimeCard from './OpsWorkerRuntimeCard.vue'

function snapshot(): OpsCodexTransportStatus {
  return {
    mode: 'selected', selected_accounts: 12, healthy: true, degraded: false,
    target_version: '0.177.3', protocol_version: '0.177.3', build: '0.2.29.9',
    http: { rust_attempts: 4, go_attempts: 1, rust_responses: 3, transport_errors: 1, header_time_us: 51000 },
    ws: {
      rust_attempts: 3, go_attempts: 2, rust_responses: 3, transport_errors: 0, header_time_us: 9000,
      rust_writes: 76, go_writes: 84,
    },
    in_flight: 5, stream_errors: 7, fallbacks: 17, socket_unavailable: 0, recovery_holds: 11,
    connect_failures: 6, blocked_replays: 3, recoveries: 2, degraded_ms: 325,
    active_http: 5, active_ws: 31, queued: 0, resident_bytes: 65536, fd_count: 51,
  }
}

function runtime(codex_transport?: OpsCodexTransportStatus) {
  return { scope: 'process', workers: [], codex_transport }
}

function render(status?: OpsCodexTransportStatus, locale = 'en') {
  const i18n = createI18n({ legacy: false, locale, messages: { en: { admin: en }, zh: { admin: zh } } })
  return mount(OpsWorkerRuntimeCard, {
    global: { plugins: [i18n] },
    props: { status: runtime(status) },
  })
}

describe('Codex outbound status', () => {
  it.each([['en', en], ['zh', zh]] as const)('separates attempts, WS writes and live gauges in %s', (locale, messages) => {
    const section = render(snapshot(), locale).get('section')
    const copy = messages.ops.codexTransport
    expect(section.text()).toContain(copy.title)
    expect(section.text()).toContain(copy.scope)
    expect(section.text()).not.toContain('admin.ops.')
    expect(section.get('dl').findAll('dd').map(node => node.text())).toEqual([
      copy.selected.replace('{count}', '12'), copy.healthy, '0.177.3', '0.177.3', '0.177.3', '0.2.29.9', copy.normal,
    ])
    expect(section.findAll('td').map(node => node.text())).toEqual([
      '4', '3', '1', '2', '3', '3', '1', '0', '12.75', '3',
    ])
    expect(section.get('details dl').findAll('dd').map(node => node.text())).toEqual([
      '76', '84', '5', '5', '31', '0', '65,536', '51', '7', '0', '11', '6', '3', '17', '2', '325',
    ])
  })

  it('hides the section for older responses and differentiates absent measurements from zeros', () => {
    expect(render().find('section').exists()).toBe(false)
    const status = snapshot()
    delete status.ws.rust_writes
    delete status.fd_count
    delete status.recovery_holds
    status.http.rust_attempts = 0
    status.ws.header_time_us = 0
    const section = render(status).get('section')
    const missing = en.ops.noData
    expect(section.get('tbody tr:last-child').findAll('td').map(node => node.text())).toEqual([missing, '0'])
    const counters = section.get('details dl').findAll('dd')
    expect(counters[0].text()).toBe(missing)
    expect(counters[7].text()).toBe(missing)
    expect(counters[10].text()).toBe(missing)
  })

  it('does not report a pinned client as active when disabled, unhealthy or mismatched', () => {
    const s = snapshot()
    const copy = en.ops.codexTransport
    for (const [status, expected] of [
      [{ ...s, mode: 'off', healthy: false }, copy.off],
      [{ ...s, healthy: false }, copy.unavailable],
      [{ ...s, mode: 'invalid' }, copy.healthy],
      [{ ...s, protocol_version: '0.1.0' }, copy.healthy],
    ] as const) {
      const fields = render(status).get('dl').findAll('dd')
      expect(fields[1].text()).toBe(expected)
      expect(fields[3].text()).toBe(en.ops.noData)
      if (!status.healthy) expect(fields[5].text()).toBe(en.ops.noData)
    }
  })

  it('refreshes rollout and fallback state without collapsing the metrics', async () => {
    const wrapper = render({ ...snapshot(), mode: 'all', degraded: true })
    const copy = en.ops.codexTransport
    expect(wrapper.text()).toContain(copy.all)
    expect(wrapper.text()).toContain(copy.degraded)
    wrapper.get('details').element.setAttribute('open', '')
    await wrapper.setProps({ status: runtime(snapshot()) })
    expect(wrapper.text()).toContain(copy.normal)
    expect(wrapper.text()).not.toContain(copy.degraded)
    expect(wrapper.get('details').element.hasAttribute('open')).toBe(true)
  })
})
