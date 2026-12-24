import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import { reactive } from 'vue'
import { createI18n } from 'vue-i18n'

import zh from '@/i18n/locales/zh'
import AccountTableFilters from '../AccountTableFilters.vue'

describe('account filter labels', () => {
  it.each([
    ['platform', 'OpenAI', '全部平台', '平台'],
    ['type', 'OAuth', '全部类型', '全部类型'],
    ['plan_type', 'Business Premium', '全部订阅类型', '订阅类型'],
    ['status', '正常', '全部状态', '全部状态'],
    ['privacy_mode', '未设置', '全部 Privacy 状态', '全部 Privacy 状态'],
    ['group', '未分配分组', '全部分组', '全部分组']
  ])('shows an explicit reset option for %s and clears only that filter', async (key, active, reset, title) => {
    const filters = reactive({
      platform: 'openai', type: 'oauth', plan_type: 'self_serve_business_prolite',
      status: 'active', privacy_mode: '__unset__', group: 'ungrouped'
    })
    const expected = { ...filters, [key]: '' }
    const wrapper = mount(AccountTableFilters, {
      props: {
        searchQuery: '',
        filters,
        'onUpdate:filters': values => Object.assign(filters, values)
      },
      global: {
        plugins: [createI18n({ legacy: false, locale: 'zh', messages: { zh } })],
        stubs: { teleport: true }
      }
    })
    try {
      const trigger = wrapper.findAll('.select-trigger').find(button => button.text() === active)!
      await trigger.trigger('click')
      const firstOption = wrapper.get('[role="option"]')
      expect(firstOption.text()).toBe(reset)
      await firstOption.trigger('click')
      expect(filters).toEqual(expected)
      expect(trigger.text()).toBe(title)
    } finally {
      wrapper.unmount()
    }
  })
})
