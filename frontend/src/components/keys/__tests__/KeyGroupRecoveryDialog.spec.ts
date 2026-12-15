import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import KeyGroupRecoveryDialog from '../KeyGroupRecoveryDialog.vue'

const { getAvailable, getRebindOption, update } = vi.hoisted(() => ({
  getAvailable: vi.fn(), getRebindOption: vi.fn(), update: vi.fn()
}))
vi.mock('@/api', () => ({ keysAPI: { getRebindOption, update }, userGroupsAPI: { getAvailable } }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key })
}))
const group = { id: 5, status: 'active', name: 'Allowed', rate_multiplier: 2, platform: 'openai' }
const preview = {
  from_group_id: 4, group, user_rate_multiplier: 0.5, models: ['model-a', 'model-b'], model_rate_overrides: { 'model-b': 1 }
}
const render = async () => {
  const wrapper = mount(KeyGroupRecoveryDialog, {
    props: { keyId: 7, keyName: 'Key name', fromGroupId: 4, reason: 'Deleted' },
    global: { stubs: {
      BaseDialog: { template: '<section><slot/><slot name="footer"/></section>' },
      GroupOptionItem: true
    } }
  })
  await flushPromises()
  return wrapper
}

describe('key group recovery', () => {
  beforeEach(() => {
    getAvailable.mockReset().mockResolvedValue([group, { ...group, id: 4 }, { ...group, id: 6, status: 'inactive' }])
    getRebindOption.mockReset().mockResolvedValue(preview)
    update.mockReset()
  })

  it('lists eligible choices, rates and models before a separate group-only confirmation', async () => {
    const wrapper = await render()
    expect(wrapper.text()).toContain('Deleted')
    expect(wrapper.findAll('option')).toHaveLength(2)
    expect(wrapper.get('.btn-primary').attributes('disabled')).toBeDefined()
    await wrapper.get('select').setValue('5')
    await flushPromises()
    expect(getRebindOption).toHaveBeenCalledWith(7, 5)
    expect(wrapper.findAll('li').map((el) => el.text())).toEqual(['model-a0.5×', 'model-b1×'])
    expect(update).not.toHaveBeenCalled()
    await wrapper.get('.btn-primary').trigger('click')
    await flushPromises()
    expect(update).toHaveBeenCalledWith(7, { from_group_id: 4, confirm_rebind: true, group_id: 5 })
    expect(wrapper.emitted('updated')).toHaveLength(1)
  })

  it('prevents stale responses or a lost grant from silently authorizing a different target', async () => {
    getAvailable.mockResolvedValueOnce([group, { ...group, id: 8 }]).mockResolvedValueOnce([])
    let resolve!: (data: typeof preview) => void
    getRebindOption.mockReturnValueOnce(new Promise((done) => { resolve = done }))
    getRebindOption.mockResolvedValueOnce({ ...preview, group: { ...group, id: 8 }, models: ['new-model'] })
    const wrapper = await render()
    await wrapper.get('select').setValue('5')
    await wrapper.get('select').setValue('8')
    resolve(preview)
    await flushPromises()
    expect(wrapper.text()).toContain('new-model')
    expect(wrapper.text()).not.toContain('model-a')
    update.mockRejectedValueOnce({ status: 403 })
    await wrapper.get('.btn-primary').trigger('click')
    await flushPromises()
    expect(update).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[role="alert"]').text()).toContain('recovery.changed')
    expect(wrapper.find('select').exists()).toBe(false)
    expect(wrapper.get('.btn-primary').attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('updated')).toBeUndefined()
  })

  it('shows the empty permission state and never submits without a preview', async () => {
    getAvailable.mockResolvedValue([])
    const wrapper = await render()
    expect(wrapper.text()).toContain('recovery.noEligible')
    expect(wrapper.get('.btn-primary').attributes('disabled')).toBeDefined()
    expect(update).not.toHaveBeenCalled()
  })
})
