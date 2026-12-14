import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DOMWrapper, flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'

import AccountsView from '../AccountsView.vue'
import AccountActionMenu from '@/components/admin/account/AccountActionMenu.vue'
import AccountStatusIndicator from '@/components/account/AccountStatusIndicator.vue'
import UsageProgressBar from '@/components/account/UsageProgressBar.vue'
import { i18n } from '@/i18n'

const {
  listAccounts,
  listWithEtag,
  getById,
  getBatchTodayStatsWithEtag,
  getBatchUsage,
  getUsage,
  getUpstreamBillingProbeSettings,
  getAllProxies,
  getAllGroups,
  refreshCredentials,
  syncUpstreamGroup,
  showError,
  showWarning,
  showSuccess
} = vi.hoisted(() => ({
  listAccounts: vi.fn(),
  listWithEtag: vi.fn(),
  getById: vi.fn(),
  getBatchTodayStatsWithEtag: vi.fn(),
  getBatchUsage: vi.fn(),
  getUsage: vi.fn(),
  getUpstreamBillingProbeSettings: vi.fn(),
  getAllProxies: vi.fn(),
  getAllGroups: vi.fn(),
  refreshCredentials: vi.fn(),
  syncUpstreamGroup: vi.fn(),
  showError: vi.fn(),
  showWarning: vi.fn(),
  showSuccess: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      list: listAccounts,
      getById,
      listWithEtag,
      getBatchTodayStatsWithEtag,
      getBatchUsage,
      getUsage,
      getUpstreamBillingProbeSettings,
      delete: vi.fn(),
      batchClearError: vi.fn(),
      batchRefresh: vi.fn(),
      toggleSchedulable: vi.fn(),
      refreshCredentials,
      syncUpstreamGroup
    },
    proxies: { getAllWithCount: getAllProxies },
    groups: { getAll: getAllGroups }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showError, showWarning, showSuccess, showInfo: vi.fn() })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ token: 'test-token', isSimpleMode: false })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return { ...actual, useI18n: () => ({ t: (key: string) => key }) }
})

const DataTableStub = defineComponent({
  props: { data: { type: Array, default: () => [] }, loading: Boolean },
  template: `
    <div>
      <template v-if="!loading"><div v-for="row in data" :key="row.id" :data-account-name="row.name">
        <slot name="cell-name" :row="row" :value="row.name" />
        <slot name="cell-groups" :row="row" />
        <slot name="cell-status" :row="row" />
        <slot name="cell-usage" :row="row" />
        <slot name="cell-actions" :row="row" />
      </div></template>
    </div>
  `
})

const AccountGroupsCellStub = defineComponent({
  props: { groups: { type: Array, default: () => [] } },
  template: '<span data-test="account-groups">{{ groups.map(group => group.name).join(",") }}</span>'
})

const CreateAccountModalStub = defineComponent({
  name: 'CreateAccountModal',
  props: { show: Boolean, proxies: Array },
  emits: ['close', 'created'],
  template: '<div data-test="create-account" />'
})

const EditAccountModalStub = defineComponent({
  props: { show: Boolean, account: { type: Object, default: null }, proxies: Array },
  template: '<div data-test="edit-account">{{ show ? account?.name : "" }}</div>'
})

const AccountTestModalStub = defineComponent({
  props: { show: Boolean, account: { type: Object, default: null } },
  template: '<div data-test="test-account">{{ show ? account?.name : "" }}</div>'
})

const AccountStatsModalStub = defineComponent({
  props: { show: Boolean, account: { type: Object, default: null } },
  template: '<div data-test="stats-account">{{ show ? account?.name : "" }}</div>'
})

function mountView(stubActionMenu = true, renderQuota = false) {
  return mount(AccountsView, {
    attachTo: document.body,
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: { template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>' },
        DataTable: DataTableStub,
        AccountTableActions: { name: 'AccountTableActions', template: `<div><button data-test="manual-refresh" @click="$emit('refresh')">refresh</button><button data-test="open-create" @click="$emit('create')">create</button><slot name="after" /></div>` },
        AccountTableFilters: true,
        AccountBulkActionsBar: true,
        Pagination: true,
        ConfirmDialog: true,
        AccountActionMenu: stubActionMenu,
        ImportDataModal: true,
        ReAuthAccountModal: true,
        AccountTestModal: AccountTestModalStub,
        AccountStatsModal: AccountStatsModalStub,
        SyncFromCrsModal: true,
        TempUnschedStatusModal: true,
        ErrorPassthroughRulesModal: true,
        TLSFingerprintProfilesModal: true,
        CreateAccountModal: CreateAccountModalStub,
        EditAccountModal: EditAccountModalStub,
        BulkEditAccountModal: true,
        PlatformTypeBadge: true,
        AccountCapacityCell: true,
        AccountStatusIndicator: !renderQuota,
        AccountTodayStatsCell: true,
        AccountGroupsCell: AccountGroupsCellStub,
        AccountUsageCell: !renderQuota,
        UpstreamBillingRateCell: true,
        HelpTooltip: true,
        Icon: true,
        Teleport: stubActionMenu
      }
    }
  })
}

const listRow = {
  id: 42,
  name: 'compact row',
  platform: 'openai',
  type: 'oauth',
  status: 'active',
  schedulable: true,
  concurrency: 2,
  priority: 1,
  group_ids: [7],
  extra: {},
  credentials: {}
}

const fullAccount = {
  ...listRow,
  groups: [{ id: 7, name: 'codex', platform: 'openai' }],
  account_groups: [{ account_id: 42, group_id: 7 }],
  credentials: { api_key: 'redacted' },
  extra: { detail_only: true }
}

describe('admin AccountsView lite account list', () => {
  beforeEach(() => {
    localStorage.clear()
    listAccounts.mockReset().mockResolvedValue({ items: [listRow], total: 1, page: 1, page_size: 50, pages: 1 })
    listWithEtag.mockReset().mockResolvedValue({ notModified: true, etag: 'compact-etag', data: null })
    getById.mockReset().mockResolvedValue(fullAccount)
    getBatchTodayStatsWithEtag.mockReset().mockResolvedValue({ notModified: false, etag: null, data: { stats: {} } })
    getBatchUsage.mockReset().mockResolvedValue({ usage: {}, errors: {} })
    getUsage.mockReset()
    getUpstreamBillingProbeSettings.mockReset().mockResolvedValue({ enabled: true })
    getAllProxies.mockReset().mockResolvedValue([])
    getAllGroups.mockReset().mockResolvedValue([{ id: 7, name: 'codex', platform: 'openai' }])
    refreshCredentials.mockReset()
    syncUpstreamGroup.mockReset()
    showError.mockReset()
    showWarning.mockReset()
    showSuccess.mockReset()
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })

  it('loads proxies with account counts and passes them to create and edit modals', async () => {
    const proxies = [
      { id: 1, name: 'Unused proxy', account_count: 0 },
      { id: 2, name: 'Shared proxy', account_count: 7 }
    ]
    getAllProxies.mockResolvedValue(proxies)
    const wrapper = mountView()
    await flushPromises()

    expect(getAllProxies).toHaveBeenCalledTimes(1)
    expect(wrapper.findComponent({ name: 'CreateAccountModal' }).exists()).toBe(false)
    await wrapper.get('[data-test="open-create"]').trigger('click')
    await flushPromises()
    expect(wrapper.findComponent({ name: 'CreateAccountModal' }).props('proxies')).toEqual(proxies)
    wrapper.getComponent({ name: 'CreateAccountModal' }).vm.$emit('close')
    await flushPromises()
    await wrapper.findAll('button').find(button => button.text().includes('common.edit'))!.trigger('click')
    await flushPromises()
    expect(wrapper.findComponent(EditAccountModalStub).props('proxies')).toEqual(proxies)
    wrapper.unmount()
  })

  it('reloads proxy account counts each time the create dialog opens and keeps them on failure', async () => {
    const initial = [{ id: 2, name: 'Shared proxy', account_count: 7 }]
    const refreshed = [{ id: 2, name: 'Shared proxy', account_count: 8 }]
    getAllProxies.mockResolvedValueOnce(initial).mockResolvedValueOnce(refreshed).mockRejectedValueOnce(new Error('offline'))
    vi.spyOn(console, 'error').mockImplementation(() => {})
    const wrapper = mountView()
    await flushPromises()
    const createModal = () => wrapper.findComponent({ name: 'CreateAccountModal' })
    expect(createModal().exists()).toBe(false)

    await wrapper.get('[data-test="open-create"]').trigger('click')
    await flushPromises()
    expect(getAllProxies).toHaveBeenCalledTimes(2)
    expect(createModal().props('proxies')).toEqual(refreshed)

    createModal().vm.$emit('close')
    await flushPromises()
    expect(getAllProxies).toHaveBeenCalledTimes(2)

    await wrapper.get('[data-test="open-create"]').trigger('click')
    await flushPromises()
    expect(getAllProxies).toHaveBeenCalledTimes(3)
    expect(createModal().props('proxies')).toEqual(refreshed)
    wrapper.unmount()
  })

  it('applies an older proxy response when a newer refresh fails, but never lets it overwrite a newer one', async () => {
    type ProxyList = Array<{ id: number; name: string; account_count: number }>
    const deferred = () => {
      let resolve!: (value: ProxyList) => void
      let reject!: (reason: Error) => void
      const promise = new Promise<ProxyList>((res, rej) => { resolve = res; reject = rej })
      return { promise, resolve, reject }
    }
    vi.spyOn(console, 'error').mockImplementation(() => {})
    const createModal = (wrapper: ReturnType<typeof mountView>) => wrapper.findComponent({ name: 'CreateAccountModal' })

    // Mount request is slow; the dialog-open request fails first.
    const mountLoad = deferred()
    const openLoad = deferred()
    getAllProxies.mockReturnValueOnce(mountLoad.promise).mockReturnValueOnce(openLoad.promise)
    let wrapper = mountView()
    await flushPromises()
    await wrapper.get('[data-test="open-create"]').trigger('click')
    openLoad.reject(new Error('offline'))
    await flushPromises()
    mountLoad.resolve([{ id: 1, name: 'Shared proxy', account_count: 3 }])
    await flushPromises()
    expect(createModal(wrapper).props('proxies')).toEqual([{ id: 1, name: 'Shared proxy', account_count: 3 }])
    wrapper.unmount()

    // Mount request is slow; the dialog-open request succeeds first with newer counts.
    const slowMount = deferred()
    const fastOpen = deferred()
    getAllProxies.mockReset().mockReturnValueOnce(slowMount.promise).mockReturnValueOnce(fastOpen.promise)
    wrapper = mountView()
    await flushPromises()
    await wrapper.get('[data-test="open-create"]').trigger('click')
    fastOpen.resolve([{ id: 1, name: 'Shared proxy', account_count: 4 }])
    await flushPromises()
    slowMount.resolve([{ id: 1, name: 'Shared proxy', account_count: 3 }])
    await flushPromises()
    expect(createModal(wrapper).props('proxies')).toEqual([{ id: 1, name: 'Shared proxy', account_count: 4 }])
    wrapper.unmount()
  })

  it('refreshes proxy account counts after accounts are created while the dialog stays open', async () => {
    const before = [{ id: 2, name: 'Shared proxy', account_count: 7 }]
    const after = [{ id: 2, name: 'Shared proxy', account_count: 9 }]
    getAllProxies.mockResolvedValueOnce(before).mockResolvedValueOnce(before).mockResolvedValueOnce(after)
    const wrapper = mountView()
    await flushPromises()
    await wrapper.get('[data-test="open-create"]').trigger('click')
    await flushPromises()
    const createModal = wrapper.findComponent({ name: 'CreateAccountModal' })
    expect(createModal.props('proxies')).toEqual(before)

    createModal.vm.$emit('created')
    await flushPromises()
    expect(getAllProxies).toHaveBeenCalledTimes(3)
    expect(createModal.props('proxies')).toEqual(after)
    wrapper.unmount()
  })

  it('saves upstream group text for just the selected account and its observed version', async () => {
    const selected = { ...listRow, type: 'apikey', updated_at: '2026-11-24T10:00:00Z' }
    const other = { ...selected, id: 43, name: 'other upstream' }
    const saved = { id: selected.id, name: 'upstream group', notes: 'upstream notes', updated_at: '2026-11-24T10:01:00Z' }
    listAccounts.mockResolvedValueOnce({ items: [selected, other], total: 2, pages: 1 })
    syncUpstreamGroup.mockResolvedValueOnce({ account: saved, changed: true })
    const wrapper = mountView()
    await flushPromises()

    await wrapper.get('[data-account-name="compact row"] [aria-label="admin.accounts.upstreamBilling.saveGroup"]').trigger('click')
    await flushPromises()

    expect(syncUpstreamGroup.mock.calls).toEqual([[selected.id, selected.updated_at]])
    expect(getById).not.toHaveBeenCalled()
    expect(wrapper.getComponent(DataTableStub).props('data')).toEqual([{ ...selected, ...saved }, other])
    expect(showSuccess).toHaveBeenCalledWith('admin.accounts.upstreamBilling.groupSynced')
    wrapper.unmount()
  })

  it('requests 50 lite rows on the first page with the standard site default', async () => {
    vi.stubGlobal('__APP_CONFIG__', {
      table_default_page_size: 20,
      table_page_size_options: [10, 20, 50, 100]
    })
    const wrapper = mountView()
    await flushPromises()

    expect(listAccounts).toHaveBeenCalledWith(
      1,
      50,
      expect.objectContaining({ lite: '1' }),
      expect.objectContaining({ signal: expect.any(AbortSignal) })
    )
    wrapper.unmount()
  })

  it('keeps existing rows mounted and busy while a manual list refresh is pending', async () => {
    const wrapper = mountView()
    await flushPromises()
    const row = wrapper.get('[data-account-name="compact row"]').element
    let finish: (value: unknown) => void = () => {}
    listAccounts.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    await wrapper.get('[data-test="manual-refresh"]').trigger('click')
    await flushPromises()
    expect(wrapper.getComponent(DataTableStub).props('loading')).toBe(false)
    expect(wrapper.get('[data-account-name="compact row"]').element).toBe(row)
    expect(wrapper.find('[aria-busy="true"]').attributes()).toHaveProperty('inert')
    finish({ items: [{ ...listRow, name: 'updated row' }], total: 1, page: 1, page_size: 20, pages: 1 })
    await flushPromises()
    expect(wrapper.get('[data-account-name="updated row"]').element).toBe(row)
    expect(wrapper.find('[aria-busy="true"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('still shows initial loading when no rows are available', async () => {
    let finish: (value: unknown) => void = () => {}
    listAccounts.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const wrapper = mountView()
    await flushPromises()
    expect(wrapper.getComponent(DataTableStub).props('loading')).toBe(true)
    finish({ items: [listRow], total: 1, page: 1, page_size: 20, pages: 1 })
    await flushPromises()
    wrapper.unmount()
  })

  it('maps group_ids through the group catalog for the table cell', async () => {
    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.get('[data-test="account-groups"]').text()).toBe('codex')
    wrapper.unmount()
  })

  it('keeps the action menu open during internal scrolling but closes it on table scrolling', async () => {
    const wrapper = mountView(false)
    await flushPromises()

    const trigger = wrapper.findAll('button').find(button => button.text() === 'common.more')!
    await trigger.trigger('click')
    const menu = new DOMWrapper(document.body.querySelector('.action-menu-content')!)
    menu.element.dispatchEvent(new Event('scroll'))
    await flushPromises()
    expect(wrapper.findComponent(AccountActionMenu).props('show')).toBe(true)

    menu.get('button').element.dispatchEvent(new Event('scroll'))
    await flushPromises()
    expect(wrapper.findComponent(AccountActionMenu).props('show')).toBe(true)

    wrapper.getComponent(DataTableStub).element.dispatchEvent(new Event('scroll'))
    await flushPromises()
    expect(wrapper.findComponent(AccountActionMenu).props('show')).toBe(false)
    wrapper.unmount()
  })

  it('keeps lite=1 on automatic ETag refreshes', async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    localStorage.setItem('account-auto-refresh', JSON.stringify({ enabled: true, interval_seconds: 5 }))
    const wrapper = mountView()
    await flushPromises()

    await vi.advanceTimersByTimeAsync(6000)
    await flushPromises()

    expect(listWithEtag).toHaveBeenCalledWith(
      1,
      50,
      expect.objectContaining({ lite: '1' }),
      expect.objectContaining({ etag: null })
    )
    wrapper.unmount()
  })

  it('refreshes the visible GPT quota windows, 429 state and credits from local data every five minutes', async () => {
    vi.spyOn(i18n.global, 't').mockImplementation((key) => String(key))
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-11-20T00:00:00Z'))
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const other = { ...listRow, id: 43, platform: 'anthropic', type: 'apikey' }
    const page = { page: 1, page_size: 50, total: 2, pages: 1 }
    listAccounts.mockResolvedValue({ ...page, items: [{ ...listRow, extra: {} }, other] })
    const snapshots = {
      codex_reset_credit_snapshot: { available_count: 0, credits: [], fetched_at: 100 },
      codex_credits_snapshot: { credits: { has_credits: true, unlimited: false, balance: '123' }, fetched_at: 100 },
      codex_usage_updated_at: '2026-11-20T00:04:50Z',
      codex_usage_observed_at_us: Date.parse('2026-11-20T00:04:50Z') * 1000,
      codex_5h_used_percent: 23, codex_5h_reset_at: '2026-11-20T04:00:00Z',
      codex_7d_used_percent: 45, codex_7d_reset_at: '2026-11-24T12:00:00Z'
    }
    const rateLimitedUntil = '2026-11-20T00:06:30Z'
    listWithEtag.mockResolvedValueOnce({
      notModified: false, etag: 'quota-1',
      data: { ...page, items: [
        { ...other, name: 'unrelated update' },
        { ...listRow, name: 'another update', rate_limit_reset_at: rateLimitedUntil, extra: { ...snapshots, unrelated: true } }
      ] }
    })
    const wrapper = mountView(true, true)
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    await flushPromises()
    expect(getBatchUsage.mock.calls).toEqual([[[42], false, 'passive']])
    getBatchTodayStatsWithEtag.mockClear()
    getBatchUsage.mockClear().mockResolvedValueOnce({ usage: { 42: {
      five_hour: { utilization: 23, resets_at: snapshots.codex_5h_reset_at, window_stats: { requests: 3, tokens: 42, cost: 1 } },
      seven_day: { utilization: 45, resets_at: snapshots.codex_7d_reset_at, window_stats: { requests: 30, tokens: 420, cost: 10 } }
    } }, errors: {} })
    expect(wrapper.get('[data-testid="codex-credits"] span').text()).toBe('—')
    await vi.advanceTimersByTimeAsync(299_999)
    expect(listWithEtag).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(1)
    expect(listWithEtag).toHaveBeenCalledTimes(1)
    expect(wrapper.getComponent(DataTableStub).props('data')).toEqual([{ ...listRow, rate_limit_reset_at: rateLimitedUntil, extra: snapshots }, other])
    await vi.advanceTimersByTimeAsync(1)
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    expect(getBatchUsage).toHaveBeenCalledWith([42], false, 'passive')
    const [fiveHour, sevenDay] = wrapper.findAllComponents(UsageProgressBar)
    expect(fiveHour.props()).toMatchObject({ utilization: 23, resetsAt: snapshots.codex_5h_reset_at, windowStats: { tokens: 42 } })
    expect(sevenDay.props()).toMatchObject({ utilization: 45, resetsAt: snapshots.codex_7d_reset_at, windowStats: { tokens: 420 } })
    expect(wrapper.text()).toContain('admin.accounts.status.rateLimited')
    expect(wrapper.get('[data-testid="reset-credit-count"]').text()).toContain('count0')
    expect(wrapper.get('[data-testid="codex-credits"] span').text()).toBe('123')
    await vi.advanceTimersByTimeAsync(300_000)
    expect(wrapper.text()).not.toContain('admin.accounts.status.rateLimited')
    expect(getBatchUsage).toHaveBeenCalledTimes(1)
    expect(listWithEtag).toHaveBeenLastCalledWith(1, 50, expect.objectContaining({ lite: '1' }), expect.objectContaining({ etag: 'quota-1' }))
    expect(getBatchTodayStatsWithEtag).not.toHaveBeenCalled()
    expect(listAccounts).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('adds, expires and clears model cooldowns while the GPT account stays active', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-11-20T00:00:00Z'))
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const page = { total: 1, pages: 1 }
    const withCooldown = (reset: string) => ({
      ...listRow,
      extra: {
        model_rate_limits: {
          'gpt-5.2': {
            reason: 'openai_model_unavailable',
            rate_limited_at: '2026-11-20T00:00:00Z',
            rate_limit_reset_at: reset
          }
        }
      }
    })
    listAccounts.mockResolvedValueOnce({ ...page, items: [{ ...listRow }] })
    listWithEtag
      .mockResolvedValueOnce({ notModified: false, etag: 'added', data: { ...page, items: [withCooldown('2026-11-20T00:05:30Z')] } })
      .mockResolvedValueOnce({ notModified: false, etag: 'renewed', data: { ...page, items: [withCooldown('2026-11-20T00:40:00Z')] } })
      .mockResolvedValueOnce({ notModified: false, etag: 'cleared', data: { ...page, items: [listRow] } })
    const wrapper = mountView(true, true)
    await flushPromises()
    const status = () => wrapper.getComponent(AccountStatusIndicator)
    await vi.advanceTimersByTimeAsync(300_000)
    expect(status().text()).toContain('gpt-5.2')
    expect(status().text()).toContain('admin.accounts.status.modelUnavailable')
    expect(status().get('.badge').text()).toBe('admin.accounts.status.active')
    await vi.advanceTimersByTimeAsync(60_000)
    expect(status().text()).not.toContain('gpt-5.2')
    expect(listWithEtag).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(240_000)
    expect(status().text()).toContain('gpt-5.2')
    await vi.advanceTimersByTimeAsync(300_000)
    expect(status().text()).not.toContain('gpt-5.2')
    expect(status().get('.badge').text()).toBe('admin.accounts.status.active')
    wrapper.unmount()
  })

  it('updates GPT 401 errors and recovery without replacing the row on the five-minute poll', async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    const account = { ...listRow, error_message: null, updated_at: '2026-11-20T00:00:00Z' }
    const other = { ...account, id: 43, name: 'other upstream', platform: 'anthropic' }
    const page = { total: 2, pages: 1 }
    listAccounts.mockResolvedValueOnce({ ...page, items: [{ ...account }, { ...other }] })
    const error = { status: 'error', error_message: 'OpenAI upstream authentication failed (401)', schedulable: false }
    listWithEtag.mockResolvedValueOnce({
      notModified: false, etag: 'error',
      data: { ...page, items: [
        { ...account, ...error, name: 'renamed upstream', updated_at: '2026-11-20T00:01:00Z' },
        { ...other, ...error }
      ] }
    })
    const wrapper = mountView(true, true)
    await flushPromises()
    const rowStatus = () => wrapper.getComponent(AccountStatusIndicator)
    expect(rowStatus().get('.badge').text()).toBe('admin.accounts.status.active')

    await vi.advanceTimersByTimeAsync(300_000)
    expect(rowStatus().get('.badge').text()).toBe('401')
    expect(rowStatus().text()).toContain(error.error_message)
    expect(wrapper.getComponent(DataTableStub).props('data')).toEqual([{ ...account, ...error }, other])

    listWithEtag.mockResolvedValueOnce({
      notModified: false, etag: 'recovered',
      data: { ...page, items: [{ ...account, updated_at: '2026-11-20T00:06:00Z' }, other] }
    })
    await vi.advanceTimersByTimeAsync(300_000)
    expect(rowStatus().get('.badge').text()).toBe('admin.accounts.status.active')
    expect(rowStatus().text()).not.toContain(error.error_message)
    expect(wrapper.getComponent(DataTableStub).props('data')).toEqual([account, other])
    expect(listWithEtag).toHaveBeenCalledTimes(2)
    expect(listWithEtag).toHaveBeenLastCalledWith(1, 50, expect.anything(), expect.objectContaining({ etag: 'error' }))
    expect(listAccounts).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('reconciles the rate-limited page and total from the five-minute poll', async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    localStorage.setItem('account-filter-values', JSON.stringify({ status: 'rate_limited' }))
    localStorage.setItem('account-hidden-columns', '[]')
    const limited = { ...listRow, rate_limit_reset_at: '2099-07-11T13:00:00Z' }
    const other = { ...limited, id: 43 }
    const replacement = { ...limited, id: 44 }
    const pagination = { page: 1, page_size: 50, pages: 1 }
    listAccounts.mockResolvedValueOnce({ ...pagination, items: [limited, other], total: 2 })
    listWithEtag
      .mockResolvedValueOnce({
        notModified: false, etag: 'filtered-1',
        data: { ...pagination, items: [replacement], total: 1 }
      })
      .mockResolvedValueOnce({
        notModified: false, etag: 'filtered-2',
        data: { ...pagination, items: [], total: 0 }
      })
    const wrapper = mountView()
    await flushPromises()
    const table = wrapper.getComponent(DataTableStub)
    const pageControls = () => wrapper.findComponent({ name: 'Pagination' })
    expect(table.props('data')).toEqual([limited, other])
    expect(pageControls().props('total')).toBe(2)
    getBatchTodayStatsWithEtag.mockClear()

    await vi.advanceTimersByTimeAsync(300_000)
    expect(table.props('data')).toEqual([replacement])
    expect(pageControls().props('total')).toBe(1)
    expect(getBatchTodayStatsWithEtag).toHaveBeenCalledWith([replacement.id], expect.anything())

    await vi.advanceTimersByTimeAsync(300_000)
    expect(table.props('data')).toEqual([])
    expect(pageControls().exists()).toBe(false)
    expect(listWithEtag).toHaveBeenCalledTimes(2)
    expect(listWithEtag).toHaveBeenLastCalledWith(
      1, 50,
      expect.objectContaining({ lite: '1', status: 'rate_limited' }),
      expect.objectContaining({ etag: 'filtered-1' })
    )
    expect(listAccounts).toHaveBeenCalledTimes(1)
    expect(getBatchTodayStatsWithEtag).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('reloads the last valid rate-limited page when the current page disappears', async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    localStorage.setItem('account-filter-values', JSON.stringify({ status: 'rate_limited' }))
    localStorage.setItem('account-hidden-columns', '[]')
    const limited = { ...listRow, rate_limit_reset_at: '2099-07-11T13:00:00Z' }
    const remaining = Array.from({ length: 50 }, (_, index) => ({ ...limited, id: 100 + index }))
    listAccounts
      .mockResolvedValueOnce({ items: remaining, page: 1, page_size: 50, total: 51, pages: 2 })
      .mockResolvedValueOnce({ items: [limited], page: 2, page_size: 50, total: 51, pages: 2 })
      .mockResolvedValueOnce({ items: remaining, page: 1, page_size: 50, total: 50, pages: 1 })
    listWithEtag.mockResolvedValueOnce({
      notModified: false, etag: 'last-page-removed',
      data: { items: [], page: 2, page_size: 50, total: 50, pages: 1 }
    })
    const wrapper = mountView()
    await flushPromises()
    const table = wrapper.getComponent(DataTableStub)
    const pageControls = wrapper.getComponent({ name: 'Pagination' })
    pageControls.vm.$emit('update:page', 2)
    await flushPromises()
    expect(table.props('data')).toEqual([limited])
    expect(pageControls.props('page')).toBe(2)
    expect(pageControls.props('total')).toBe(51)
    getBatchTodayStatsWithEtag.mockClear()

    await vi.advanceTimersByTimeAsync(300_000)
    expect(table.props('data')).toEqual(remaining)
    expect(pageControls.props('page')).toBe(1)
    expect(pageControls.props('total')).toBe(50)
    expect(listWithEtag).toHaveBeenCalledTimes(1)
    expect(listAccounts).toHaveBeenCalledTimes(3)
    expect(listAccounts).toHaveBeenLastCalledWith(
      1, 50,
      expect.objectContaining({ lite: '1', status: 'rate_limited' }),
      expect.objectContaining({ signal: expect.any(AbortSignal) })
    )
    expect(getBatchTodayStatsWithEtag).toHaveBeenCalledTimes(1)
    expect(getBatchTodayStatsWithEtag).toHaveBeenCalledWith(remaining.map(row => row.id), expect.anything())
    wrapper.unmount()
  })

  it('shows a newly created GPT account’s quota, credits and Tibo result on the import poll', async () => {
    vi.spyOn(i18n.global, 't').mockImplementation((key) => String(key))
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-11-20T00:00:00Z'))
    const other = { ...listRow, id: 43, platform: 'anthropic', type: 'apikey' }
    listAccounts.mockResolvedValueOnce({ items: [other], total: 1, pages: 1 })
    const wrapper = mountView(true, true)
    await flushPromises()
    wrapper.getComponent({ name: 'AccountTableActions' }).vm.$emit('create')
    await flushPromises()
    const createModal = wrapper.getComponent({ name: 'CreateAccountModal' })
    const page = { total: 2, pages: 1 }
    listAccounts.mockResolvedValueOnce({ ...page, items: [listRow, other] })
    createModal.vm.$emit('created')
    createModal.vm.$emit('close')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(0)
    getBatchTodayStatsWithEtag.mockClear()

    const snapshots = {
      codex_5h_used_percent: 23,
      codex_usage_updated_at: '2026-11-20T00:00:03Z',
      codex_reset_credit_snapshot: { available_count: 1, credits: [{ expires_at: '2026-11-27T00:00:00Z' }], fetched_at: 100 },
      codex_credits_snapshot: { credits: { has_credits: true, unlimited: false, balance: '123' }, fetched_at: 100 }
    }
    const accountWithQuota = { ...listRow, extra: snapshots }
    listWithEtag.mockResolvedValueOnce({
      notModified: false, etag: 'quota', data: { ...page, items: [accountWithQuota, other] }
    })
    getBatchUsage.mockResolvedValueOnce({ usage: { 42: { five_hour: { utilization: 23, resets_at: null } } }, errors: {} })
    await vi.advanceTimersByTimeAsync(5_001)
    expect(wrapper.getComponent(UsageProgressBar).props('utilization')).toBe(23)
    expect(wrapper.get('[data-testid="reset-credit-count"] span').text()).toBe('1')
    expect(wrapper.get('[data-testid="codex-credits"] span').text()).toBe('123')
    expect(wrapper.find('[data-testid="tibo-routes"]').exists()).toBe(false)

    const accountWithTibo = {
      ...accountWithQuota,
      codex_turn_tickets: [{
        model: 'gpt-6-astra',
        tibo_routes: [{ route: 'http', verdict: 'healthy', recent_samples: [{ verdict: 'healthy' }] }]
      }]
    }
    listWithEtag.mockResolvedValueOnce({
      notModified: false, etag: 'tibo', data: { ...page, items: [accountWithTibo, other] }
    })
    await vi.advanceTimersByTimeAsync(4_999)
    expect(listWithEtag).toHaveBeenLastCalledWith(1, 50, expect.objectContaining({ lite: '1' }), expect.objectContaining({ etag: 'quota' }))
    expect(wrapper.find('[data-testid="tibo-dot"][data-verdict="healthy"]').exists()).toBe(true)
    expect(getUsage).not.toHaveBeenCalled()
    expect(getBatchUsage.mock.calls).toEqual([[[42], false, 'passive'], [[42], false, 'passive']])
    expect(getBatchTodayStatsWithEtag).not.toHaveBeenCalled()

    await vi.advanceTimersByTimeAsync(110_000)
    listWithEtag.mockClear()
    await vi.advanceTimersByTimeAsync(5_000)
    expect(listWithEtag).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it.each([false, true])('preserves newer windows and accepts independent credits with full auto-refresh %s', async (enabled) => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    localStorage.setItem('account-auto-refresh', JSON.stringify({ enabled, interval_seconds: 5 }))
    const interval = enabled ? 6_000 : 300_000
    const updatedAt = '2026-11-20T01:00:00Z'
    const observedAt = Date.parse(updatedAt) * 1000 + 50
    const rateLimitedUntil = '2026-11-20T05:00:00Z'
    const current = {
      ...listRow, rate_limit_reset_at: rateLimitedUntil,
      extra: { codex_usage_updated_at: updatedAt, codex_usage_observed_at_us: observedAt, codex_5h_used_percent: 95 }
    }
    const credits = { available_count: 3, fetched_at: 100 }
    const stale = {
      ...current, rate_limit_reset_at: null,
      extra: { ...current.extra, codex_usage_observed_at_us: observedAt - 1, codex_5h_used_percent: 1, codex_reset_credit_snapshot: credits }
    }
    listAccounts.mockResolvedValue({ items: [current], total: 1, pages: 1 })
    listWithEtag.mockResolvedValueOnce({ notModified: false, etag: 'old', data: { items: [stale], total: 1, pages: 1 } })
    const wrapper = mountView()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(interval)
    expect(wrapper.getComponent(DataTableStub).props('data')).toMatchObject([{
      rate_limit_reset_at: rateLimitedUntil,
      extra: { codex_5h_used_percent: 95, codex_usage_observed_at_us: observedAt, codex_reset_credit_snapshot: credits }
    }])
    const newOwner = { ...stale, extra: { codex_reset_credit_owner_changed_at_us: observedAt + 1 } }
    listWithEtag.mockResolvedValueOnce({ notModified: false, etag: 'new-owner', data: { items: [newOwner], total: 1, pages: 1 } })
    await vi.advanceTimersByTimeAsync(interval)
    expect(wrapper.getComponent(DataTableStub).props('data')).toEqual([newOwner])
    wrapper.unmount()
  })

  it('keeps an explicit upstream query available on an empty row and discards an older list response', async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    let finish!: (value: unknown) => void
    let finishBatch!: (value: unknown) => void
    listWithEtag.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    getBatchUsage.mockReturnValueOnce(new Promise(resolve => { finishBatch = resolve }))
    const wrapper = mountView(true, true)
    await flushPromises()
    await vi.advanceTimersByTimeAsync(300_000)
    expect(getBatchUsage.mock.calls).toEqual([[[42], false, 'passive']])
    expect(getUsage).not.toHaveBeenCalled()
    const signal = listWithEtag.mock.calls[0][3].signal
    getUsage.mockResolvedValueOnce({ five_hour: { utilization: 48, resets_at: null } })
    await wrapper.findAll('button').find(button => button.text() === 'admin.accounts.usageWindow.activeQuery')!.trigger('click')
    await flushPromises()
    expect(getUsage.mock.calls).toEqual([[42, 'active', true]])
    expect(signal.aborted).toBe(true)
    finish({ notModified: false, etag: 'older', data: { items: [{ ...listRow, extra: { codex_5h_used_percent: 1 } }] } })
    finishBatch({ usage: { 42: { source: 'passive', five_hour: { utilization: 1, resets_at: null } } } })
    await flushPromises()
    expect(wrapper.getComponent(UsageProgressBar).props('utilization')).toBe(48)
    wrapper.unmount()
  })

  it.each([
    { type: 'apikey', hiddenColumns: [] },
    { type: 'oauth', hiddenColumns: ['usage', 'status'] }
  ])('skips the five-minute poll for $type rows with hidden columns $hiddenColumns', async ({ type, hiddenColumns }) => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    localStorage.setItem('account-hidden-columns', JSON.stringify(hiddenColumns))
    listAccounts.mockResolvedValue({ items: [{ ...listRow, type }], total: 1, pages: 1 })
    const wrapper = mountView()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(300_000)
    expect(listWithEtag).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('uses the full list timer once auto-refresh is enabled and resets the partial-list ETag', async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    localStorage.setItem('account-auto-refresh', JSON.stringify({ enabled: false, interval_seconds: 10 }))
    const wrapper = mountView()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(300_000)
    expect(listWithEtag).toHaveBeenCalledTimes(1)
    await wrapper.get('button[title="admin.accounts.autoRefresh"]').trigger('click')
    await wrapper.findAll('button').find(button => button.text() === 'admin.accounts.enableAutoRefresh')!.trigger('click')
    document.body.click()
    const extra = { codex_reset_credit_snapshot: { available_count: 0, fetched_at: 101 } }
    listWithEtag.mockResolvedValueOnce({ notModified: false, etag: 'full', data: {
      items: [{ ...listRow, extra }], total: 1, pages: 1
    } })
    await vi.advanceTimersByTimeAsync(11_000)
    expect(listWithEtag).toHaveBeenCalledTimes(2)
    expect(listWithEtag).toHaveBeenLastCalledWith(1, 50, expect.anything(), expect.objectContaining({ etag: null }))
    expect(wrapper.getComponent(DataTableStub).props('data')).toMatchObject([{ extra }])
    await vi.advanceTimersByTimeAsync(288_999)
    const beforeFiveMinutes = listWithEtag.mock.calls.length
    await vi.advanceTimersByTimeAsync(1)
    expect(listWithEtag).toHaveBeenCalledTimes(beforeFiveMinutes)
    wrapper.unmount()
  })

  it('keeps the credit poll idle while the tab is hidden or an account editor is open', async () => {
    vi.useFakeTimers()
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true)
    const wrapper = mountView()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(300_000)
    hidden.mockReturnValue(false)
    await wrapper.findAll('button').find(button => button.text().includes('common.edit'))!.trigger('click')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(300_000)
    expect(listWithEtag).not.toHaveBeenCalled()
    wrapper.getComponent(EditAccountModalStub).vm.$emit('close')
    await vi.advanceTimersByTimeAsync(300_000)
    expect(listWithEtag).toHaveBeenCalledTimes(1)
    wrapper.unmount()
    await vi.advanceTimersByTimeAsync(300_000)
    expect(listWithEtag).toHaveBeenCalledTimes(1)
  })

  it('discards a credit snapshot response after a filter change, even when both lists contain the same row', async () => {
    vi.useFakeTimers()
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(false)
    let finish!: (value: unknown) => void
    listWithEtag.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    const wrapper = mountView()
    await flushPromises()
    await vi.advanceTimersByTimeAsync(300_000)
    const signal = listWithEtag.mock.calls[0][3].signal
    const filters = wrapper.getComponent({ name: 'AccountTableFilters' })
    filters.vm.$emit('update:filters', { platform: 'openai' })
    filters.vm.$emit('change')
    expect(signal.aborted).toBe(true)
    const snapshot = { available_count: 0, credits: [], fetched_at: 10 }
    listAccounts.mockResolvedValue({ items: [{ ...listRow, extra: { codex_reset_credit_snapshot: snapshot } }], total: 1, pages: 1 })
    await vi.advanceTimersByTimeAsync(300)
    finish({ notModified: false, etag: 'stale', data: { items: [listRow] } })
    await flushPromises()
    expect(wrapper.getComponent(DataTableStub).props('data')).toMatchObject([{ extra: { codex_reset_credit_snapshot: snapshot } }])
    wrapper.unmount()
  })

  it('loads the full account by id before opening edit, test, and stats actions', async () => {
    const wrapper = mountView()
    await flushPromises()

    const editButton = wrapper.findAll('button').find(button => button.text().includes('common.edit'))
    expect(editButton).toBeTruthy()
    await editButton!.trigger('click')
    await flushPromises()
    expect(getById).toHaveBeenCalledWith(42)
    expect(wrapper.get('[data-test="edit-account"]').text()).toBe('compact row')

    const menu = wrapper.findComponent(AccountActionMenu)
    menu.vm.$emit('test', listRow)
    await flushPromises()
    expect(getById).toHaveBeenCalledTimes(2)
    expect(wrapper.get('[data-test="test-account"]').text()).toBe('compact row')

    menu.vm.$emit('stats', listRow)
    await flushPromises()
    expect(getById).toHaveBeenCalledTimes(3)
    expect(wrapper.get('[data-test="stats-account"]').text()).toBe('compact row')
    wrapper.unmount()
  })

  it('shows the warning and patches the account after a partial Antigravity refresh', async () => {
    refreshCredentials.mockResolvedValue({
      account: { ...fullAccount, name: 'refreshed account' },
      message: 'Token refreshed, but project_id is temporarily unavailable',
      warning: 'missing_project_id_temporary'
    })
    const wrapper = mountView(false)
    await flushPromises()

    wrapper.findComponent(AccountActionMenu).vm.$emit('refresh-token', listRow)
    await flushPromises()

    expect(refreshCredentials).toHaveBeenCalledWith(42)
    expect(wrapper.get('[data-account-name]').attributes('data-account-name')).toBe('refreshed account')
    expect(showWarning).toHaveBeenCalledWith('Token refreshed, but project_id is temporarily unavailable')
    wrapper.unmount()
  })

  it('shows an error and keeps the modal closed when detail loading fails', async () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
    getById.mockRejectedValueOnce(new Error('detail failed'))
    const wrapper = mountView()
    await flushPromises()

    const editButton = wrapper.findAll('button').find(button => button.text().includes('common.edit'))
    await editButton!.trigger('click')
    await flushPromises()

    expect(showError).toHaveBeenCalledWith('detail failed')
    expect(wrapper.find('[data-test="edit-account"]').exists()).toBe(false)
    consoleError.mockRestore()
    wrapper.unmount()
  })
})
