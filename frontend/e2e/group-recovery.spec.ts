import { expect, test, type Page, type Route } from '@playwright/test'

test.setTimeout(75_000)

const group = {
  id: 37, name: 'Example', platform: 'openai', status: 'active', subscription_type: 'standard',
  rate_multiplier: 2, is_exclusive: false, account_count: 1, active_account_count: 1,
  created_at: '2026-12-01T00:00:00Z', updated_at: '2026-12-01T00:00:00Z',
}
const target = { ...group, name: 'Available', id: 48 }
const key = {
  id: 12, name: 'Example key', user_id: 1, key: 'example-only', status: 'active', group_id: 37,
  created_at: group.created_at, updated_at: group.updated_at, quota: 10, quota_used: 3,
  usage_5h: 0, usage_1d: 0, usage_7d: 0, rate_limit_5h: 0, rate_limit_1d: 0, rate_limit_7d: 0,
  concurrency: 2, current_concurrency: 0, ip_whitelist: [], ip_blacklist: []
}

async function prepare(page: Page, locale: 'zh' | 'en', role: 'admin' | 'user') {
  const actor = { id: 1, username: 'Example', role, email: 'example@example.test', status: 'active', balance: 10, concurrency: 5 }
  const state = { deletes: [] as unknown[], updates: [] as unknown[], errors: [] as string[] }
  const impact = { group_id: 37, group_name: 'Example', user_count: 3, key_count: 4, active_subscription_count: 1, impact_token: 'review-1' }
  const json = (route: Route, data: unknown) => route.fulfill({ json: { code: 0, data, message: 'ok' } })
  const list = (items: unknown[]) => ({ items, total: items.length, page: 1, page_size: 20, pages: 1 })
  await page.addInitScript(({ actor, locale }) => {
    localStorage.setItem('auth_token', 'isolated-example')
    localStorage.setItem('auth_user', JSON.stringify(actor))
    localStorage.setItem('sub2api_locale', locale)
    localStorage.setItem(`${actor.role}_guide_1_${actor.role}_v4_interactive`, 'true')
    window.__APP_CONFIG__ = { site_name: 'Isolated example', version: 'test', backend_mode_enabled: false, custom_menu_items: [] } as typeof window.__APP_CONFIG__
  }, { actor, locale })
  page.on('pageerror', (err) => state.errors.push(err.message))
  await page.route('**/*', async (route) => {
    const req = route.request()
    const url = new URL(req.url())
    if (url.hostname !== '127.0.0.1') return route.abort()
    const path = url.pathname
    if (path.endsWith('/setup/status')) return json(route, { needs_setup: false })
    if (!path.startsWith('/api/')) return route.continue()
    if (path.endsWith('/auth/me')) return json(route, { ...actor, run_mode: 'standard' })
    if (path.endsWith('/settings/public')) return json(route, { site_name: 'Isolated example', custom_menu_items: [] })
    if (path.endsWith('/admin/groups')) return json(route, list(state.deletes.length < 2 ? [group] : []))
    if (path.endsWith('/admin/groups/37/delete-impact')) return json(route, impact)
    if (path.endsWith('/admin/groups/37') && req.method() === 'DELETE') {
      state.deletes.push(req.postDataJSON())
      if (state.deletes.length === 1) {
        impact.impact_token = 'review-2'
        impact.key_count = 5
        return route.fulfill({ status: 409, json: { code: 409, reason: 'GROUP_DELETE_IMPACT_CHANGED', data: impact } })
      }
      return json(route, { impact })
    }
    if (path.endsWith('/groups/available')) return json(route, [target])
    if (path.endsWith('/groups/rates')) return json(route, { 48: 0.1 })
    const updated = { ...key, group_id: 48, group: target }
    if (path.endsWith('/keys')) return json(route, list([state.updates.length ? updated : key]))
    if (path.endsWith('/keys/12/rebind-options/48')) return json(route, {
      group: target, from_group_id: 37, user_rate_multiplier: 0.1, models: ['example-model', 'gpt-5.6-luna'],
      model_rate_overrides: { 'gpt-5.6-luna': 0.2 }
    })
    if (path.endsWith('/keys/12') && req.method() === 'PUT') {
      state.updates.push(req.postDataJSON())
      return json(route, updated)
    }
    if (path.endsWith('/api-keys-usage')) return json(route, { stats: {} })
    if (path.includes('/summary')) return json(route, {})
    return json(route, [])
  })
  return state
}

for (const locale of ['zh', 'en'] as const) {
  test(`group deletion reconfirms changed membership in ${locale}`, async ({ page }, info) => {
    const state = await prepare(page, locale, 'admin')
    await page.goto('/admin/groups')
    await page.getByRole('button', { name: locale === 'zh' ? '删除' : 'Delete', exact: true }).first().click()
    const dialog = page.getByRole('dialog')
    await expect(dialog).toContainText(locale === 'zh' ? '受影响用户' : 'Users affected')
    await expect(dialog).toContainText('Example (#37)')
    await expect(dialog.locator('dd')).toHaveText(['3', '4', '1'])
    const submit = dialog.locator('.btn-danger')
    await expect(submit).toBeDisabled()
    expect(state.deletes).toHaveLength(0)
    await dialog.getByRole('checkbox').check()
    await submit.click()
    await expect(dialog.locator('dd')).toHaveText(['3', '5', '1'])
    await expect(dialog.getByRole('alert')).toContainText(locale === 'zh' ? '已变化' : 'changed')
    await expect(submit).toBeDisabled()
    expect(state.deletes).toEqual([{ group_id: 37, confirm: true, impact_token: 'review-1' }])
    await page.screenshot({ scale: 'css', path: info.outputPath('review.png') })
    await dialog.getByRole('checkbox').check()
    await submit.click()
    await expect(dialog).toBeHidden()
    expect(state.deletes[1]).toEqual({ group_id: 37, confirm: true, impact_token: 'review-2' })
    expect(state.errors).toEqual([])
  })

  test(`manual key recovery preserves limits in ${locale}`, async ({ page }, info) => {
    const state = await prepare(page, locale, 'user')
    await page.goto('/keys')
    const recovery = page.locator('[data-test="recover-key"]')
    await expect(recovery).toContainText(locale === 'zh' ? '原分组已删除' : 'Original group was deleted')
    await recovery.click()
    const dialog = page.getByRole('dialog')
    const submit = dialog.locator('.btn-primary')
    await expect(submit).toBeDisabled()
    await dialog.getByRole('combobox').selectOption('48')
    await expect(dialog).toContainText('example-model')
    await expect(dialog).toContainText('0.1×')
    await expect(dialog).toContainText('0.2×')
    await expect(submit).toHaveText(locale === 'zh' ? '确认改绑' : 'Confirm group change')
    expect(state.updates).toHaveLength(0)
    await page.screenshot({ scale: 'css', path: info.outputPath('recovery.png') })
    await submit.click()
    await expect(dialog).toBeHidden()
    await expect(recovery).toHaveCount(0)
    expect(state.updates).toEqual([{ confirm_rebind: true, from_group_id: 37, group_id: 48 }])
    expect(state.errors).toEqual([])
  })
}
