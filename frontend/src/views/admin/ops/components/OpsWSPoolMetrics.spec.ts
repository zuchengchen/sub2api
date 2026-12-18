import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { createI18n } from 'vue-i18n'
import type { OpsWSPoolHistogram, OpsWSPoolSnapshot } from '@/api/admin/ops'
import en from '@/i18n/locales/en/admin/ops'
import zh from '@/i18n/locales/zh/admin/ops'
import OpsWorkerRuntimeCard from './OpsWorkerRuntimeCard.vue'

function histogram(buckets: number[]): OpsWSPoolHistogram {
  return { count: buckets.reduce((n, v) => n + v, 0), bounds_ms: [0, 5, 20, 60], buckets }
}

function snapshot(): OpsWSPoolSnapshot {
  return {
    fill: { admitted: 12, used: 6, unused_closed: 2, pending: 4 },
    foreground: { delivered: 20, reused: 8, failed: 3, canceled: 2 },
    latency_ms: {
      foreground_dial_success: histogram([0, 10, 8, 1, 1]),
      foreground_dial_failure: histogram([0, 0, 0, 0, 2]),
      background_dial_success: histogram([0, 1, 1, 0, 0]),
      background_dial_failure: histogram([0, 0, 0, 0, 0]),
      foreground_queue: histogram([20, 0, 0, 0, 0]),
    },
  }
}

function render(pool: OpsWSPoolSnapshot | undefined, locale = 'en') {
  const i18n = createI18n({ legacy: false, locale, messages: { en: { admin: en }, zh: { admin: zh } } })
  return mount(OpsWorkerRuntimeCard, {
    global: { plugins: [i18n] },
    props: { status: { scope: 'process', workers: [], openai_ws_transport: { actions: {}, pool } } },
  })
}

describe('OpsWorkerRuntimeCard WebSocket pool', () => {
  it.each([['en', en], ['zh', zh]] as const)('renders localized rates and denominators in %s', (locale, messages) => {
    const wrapper = render(snapshot(), locale)
    const section = wrapper.get('details')
    for (const [key, label] of Object.entries(messages.ops.wsPool)) {
      if (key !== 'unavailable') expect(section.text()).toContain(label)
    }
    expect(section.findAll('dd').map(node => node.text())).toEqual([
      '75%', '6 / 8', '25%', '2 / 8', '40%', '8 / 20', '12', '4', '3', '2',
    ])
    expect(section.text()).not.toContain('admin.ops.')
  })

  it('shows nearest-rank upper bounds, overflow, exact zero waits and missing percentiles', () => {
    const rows = render(snapshot()).findAll('tbody tr')
    expect(rows.map(row => row.findAll('td').map(cell => cell.text()))).toEqual([
      ['20', '≤5', '≤60', '>60'],
      ['2', '>60', '>60', '>60'],
      ['2', '≤5', '≤20', '≤20'],
      ['0', en.ops.noData],
      ['20', '0', '0', '0'],
    ])
  })

  it('distinguishes pending fills and zero denominators from a measured zero rate', () => {
    const pool = snapshot()
    pool.fill = { admitted: 4, used: 0, unused_closed: 0, pending: 4 }
    pool.foreground.reused = 0
    const metrics = render(pool).findAll('dd').map(node => node.text())
    expect(metrics).toEqual([
      en.ops.noData, '0 / 0', en.ops.noData, '0 / 0', '0%', '0 / 20', '4', '4', '3', '2',
    ])
    pool.foreground.delivered = 0
    pool.latency_ms.foreground_queue = histogram([0, 0, 0, 0, 0])
    expect(render(pool).findAll('dd')[4].text()).toBe(en.ops.noData)
  })

  it('omits invalid values without discarding valid measurements', () => {
    const pool = snapshot()
    pool.fill.admitted = 3
    pool.foreground.reused = 21
    const h = pool.latency_ms
    h.foreground_dial_success.count = 0
    h.foreground_dial_failure.bounds_ms[1] = 0
    h.background_dial_success.buckets = [1, 1]
    h.background_dial_failure.buckets = [-1, 1, 0, 0, 0]
    const wrapper = render(pool)
    expect(wrapper.get('dl').findAll('dd').map(node => node.text())).toEqual(Array(3).fill(en.ops.noData))
    const rows = wrapper.findAll('tbody tr')
    for (const row of rows.slice(0, 4)) expect(row.get('td').text()).toBe(en.ops.noData)
    expect(rows[4].get('td').text()).toBe('20')
  })

  it('handles older transport data and preserves an open section while refreshing', async () => {
    const wrapper = render(undefined)
    expect(wrapper.text()).toContain(en.ops.wsPool.unavailable)
    await wrapper.setProps({ status: { scope: 'process', workers: [], openai_ws_transport: { pool: snapshot() } } })
    const section = wrapper.get('details').element as HTMLDetailsElement
    section.open = true
    await wrapper.setProps({ loading: true })
    expect(wrapper.get('details').element).toBe(section)
    expect(section.open).toBe(true)
    await wrapper.setProps({ status: null, loading: false })
    expect(wrapper.find('details').exists()).toBe(false)
    expect(wrapper.text()).toContain(en.ops.workerRuntime.unavailable)
  })
})
