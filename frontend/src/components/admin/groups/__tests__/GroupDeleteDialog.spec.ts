import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import GroupDeleteDialog from '../GroupDeleteDialog.vue'

const { getDeleteImpact, remove } = vi.hoisted(() => ({ getDeleteImpact: vi.fn(), remove: vi.fn() }))
vi.mock('@/api/admin', () => ({ adminAPI: { groups: { getDeleteImpact, delete: remove } } }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))

const impact = {
  group_id: 37, group_name: 'Target', key_count: 4, user_count: 3, active_subscription_count: 2, impact_token: 'first'
}
const render = async () => {
  const wrapper = mount(GroupDeleteDialog, {
    props: { groupId: 37 },
    global: { stubs: { BaseDialog: { template: '<section><slot/><slot name="footer"/></section>' } } }
  })
  await flushPromises()
  return wrapper
}

describe('group deletion confirmation', () => {
  beforeEach(() => {
    getDeleteImpact.mockReset().mockResolvedValue(impact)
    remove.mockReset()
  })

  it('requires review of counts, target and refreshed membership after a conflict', async () => {
    const updated = { ...impact, impact_token: 'new' }
    remove.mockRejectedValueOnce({ status: 409, reason: 'GROUP_DELETE_IMPACT_CHANGED' })
    getDeleteImpact.mockResolvedValueOnce(impact).mockResolvedValueOnce(updated)
    const wrapper = await render()
    expect(wrapper.text()).toContain('Target (#37)')
    expect(wrapper.findAll('dd').map((el) => el.text())).toEqual(['3', '4', '2'])
    expect(wrapper.get('.btn-danger').attributes('disabled')).toBeDefined()
    await wrapper.get('input').setValue(true)
    await wrapper.get('.btn-danger').trigger('click')
    await flushPromises()
    expect(remove).toHaveBeenCalledWith(37, impact)
    expect(remove).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[role="alert"]').text()).toContain('deleteReview.changed')
    expect(wrapper.get('.btn-danger').attributes('disabled')).toBeDefined()
    await wrapper.get('input').setValue(true)
    await wrapper.get('.btn-danger').trigger('click')
    await flushPromises()
    expect(remove).toHaveBeenLastCalledWith(37, updated)
    expect(wrapper.emitted('deleted')).toHaveLength(1)
  })

  it('rejects mismatched previews and permits cancellation without submitting', async () => {
    getDeleteImpact.mockResolvedValue({ ...impact, group_id: 38 })
    const wrapper = await render()
    expect(wrapper.find('.btn-danger').exists()).toBe(false)
    await wrapper.get('.btn-secondary').trigger('click')
    expect(wrapper.emitted('close')).toHaveLength(1)
    expect(remove).not.toHaveBeenCalled()
  })

  it('requires a check for subscription-only impact and no extra check when empty', async () => {
    getDeleteImpact.mockResolvedValueOnce({ ...impact, key_count: 0 })
    expect((await render()).get('.btn-danger').attributes('disabled')).toBeDefined()
    getDeleteImpact.mockResolvedValueOnce({ ...impact, key_count: 0, active_subscription_count: 0, user_count: 0 })
    const wrapper = await render()
    expect(wrapper.find('input').exists()).toBe(false)
    expect(wrapper.get('.btn-danger').attributes('disabled')).toBeUndefined()
    expect(remove).not.toHaveBeenCalled()
  })
})
