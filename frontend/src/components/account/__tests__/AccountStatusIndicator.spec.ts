import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import AccountStatusIndicator from '../AccountStatusIndicator.vue'
import type { Account } from '@/types'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

vi.mock('@/utils/format', async () => {
  const actual = await vi.importActual<typeof import('@/utils/format')>('@/utils/format')
  return {
    ...actual,
    formatCountdown: () => '1h'
  }
})

function makeAccount(overrides: Partial<Account>): Account {
  return {
    id: 1,
    name: 'account',
    platform: 'anthropic',
    type: 'oauth',
    proxy_id: null,
    concurrency: 1,
    priority: 1,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: true,
    created_at: '2026-03-15T00:00:00Z',
    updated_at: '2026-03-15T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides,
  }
}

describe('AccountStatusIndicator', () => {
  it('keeps the account active and shows a model rejection only until its deadline', async () => {
    const reset = '2026-12-12T03:35:27Z'
    const account = makeAccount({
      platform: 'openai',
      extra: {
        allow_overages: true,
        model_rate_limits: {
          'gpt-5.2': {
            rate_limited_at: '2026-12-12T03:05:27Z',
            rate_limit_reset_at: reset,
            reason: 'openai_model_unavailable'
          }
        }
      }
    })
    const wrapper = mount(AccountStatusIndicator, {
      props: { account, now: Date.parse(reset) - 1000 },
      global: { stubs: { Icon: true } }
    })
    expect(wrapper.get('.badge-success').text()).toBe('admin.accounts.status.active')
    expect(wrapper.text()).toContain('gpt-5.2')
    expect(wrapper.text()).toContain('admin.accounts.status.modelUnavailableUntil')
    expect(wrapper.text()).not.toContain('admin.accounts.status.modelRateLimitedUntil')
    expect(wrapper.text()).not.toContain('admin.accounts.status.modelCreditOveragesUntil')
    await wrapper.setProps({ now: Date.parse(reset) })
    expect(wrapper.text()).toBe('admin.accounts.status.active')
    wrapper.unmount()
  })

  it('shows an inactive OpenAI account even if previous cooldowns are still present', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          platform: 'openai',
          status: 'inactive',
          schedulable: false,
          rate_limit_reset_at: '2099-07-11T13:00:00Z',
          overload_until: '2099-07-11T13:00:00Z',
          temp_unschedulable_until: '2099-07-11T13:00:00Z',
          extra: {
            model_rate_limits: {
              'gpt-6-luna': {
                rate_limited_at: '2026-07-11T12:00:00Z',
                rate_limit_reset_at: '2099-07-11T13:00:00Z'
              }
            }
          }
        })
      },
      global: { stubs: { Icon: true } }
    })

    expect(wrapper.text()).toBe('admin.accounts.status.inactive')
  })

  it.each([
    { cooldown: { rate_limit_reset_at: '2099-07-11T13:00:00Z' }, cooldownStatus: 'rateLimited' },
    { cooldown: { overload_until: '2099-07-11T13:00:00Z' }, cooldownStatus: 'overloaded' }
  ])('prioritizes persisted OpenAI errors over $cooldownStatus', async ({ cooldown, cooldownStatus }) => {
    const account = makeAccount({
      platform: 'openai',
      type: 'oauth',
      status: 'error',
      schedulable: false,
      error_message: 'OpenAI authentication failed (401)',
      ...cooldown
    })
    const wrapper = mount(AccountStatusIndicator, { props: { account }, global: { stubs: { Icon: true } } })

    expect(wrapper.get('.badge-danger').text()).toBe('401')
    expect(wrapper.text()).toContain(account.error_message)
    await wrapper.setProps({ account: { ...account, platform: 'anthropic' } })
    expect(wrapper.get('.badge').text()).toBe(`admin.accounts.status.${cooldownStatus}`)
    wrapper.unmount()
  })

  it.each([
    ['OpenAI upstream authentication failed (401)', '401'],
    ['Authentication failed (401): {"error":{"code":"token_revoked"}}', '401'],
    ['Chat Completions authentication failed (401): unauthorized', '401'],
    ['Token revoked (401): account authentication permanently revoked', '401'],
    ['Unauthorized (401): account authentication failed permanently', '401'],
    ['OAuth 401 (no refresh_token): unauthorized', '401'],
    ['Probe configuration: Authentication failed (401): upstream message', 'admin.accounts.status.error'],
    ['Authentication failed (401) appeared in the configuration log', 'admin.accounts.status.error']
  ])('shows the appropriate badge for an OpenAI error message %s', (errorMessage, badgeText) => {
    const account = makeAccount({ platform: 'openai', status: 'error', error_message: errorMessage })
    const wrapper = mount(AccountStatusIndicator, { props: { account } })

    expect(wrapper.get('.badge-danger').text()).toBe(badgeText)
    expect(wrapper.text()).toContain(errorMessage)
    wrapper.unmount()
  })

  it('hides the 429 badge during an OpenAI error and shows it after recovery', async () => {
    const account = makeAccount({
      platform: 'openai',
      status: 'error',
      schedulable: false,
      error_message: 'OpenAI upstream authentication failed (401): token_revoked',
      rate_limit_reset_at: '2099-07-11T13:00:00Z'
    })
    const wrapper = mount(AccountStatusIndicator, { props: { account }, global: { stubs: { Icon: true } } })

    expect(wrapper.get('.badge-danger').text()).toBe('401')
    expect(wrapper.text()).not.toContain('429')
    expect(wrapper.text()).not.toContain('admin.accounts.status.rateLimitedUntil')

    await wrapper.setProps({ account: { ...account, status: 'active', schedulable: true, error_message: null } })
    expect(wrapper.text()).toContain('429')
    expect(wrapper.text()).toContain('admin.accounts.status.rateLimitedUntil')

    await wrapper.setProps({ account: { ...account, platform: 'anthropic' } })
    expect(wrapper.text()).toContain('429')
    expect(wrapper.text()).toContain('admin.accounts.status.rateLimitedUntil')
    wrapper.unmount()
  })

  it('keeps the paused badge after a healthy Tibo result arrives', async () => {
    const account = makeAccount({ platform: 'openai', type: 'oauth', schedulable: false })
    const wrapper = mount(AccountStatusIndicator, { props: { account }, global: { stubs: { Icon: true } } })
    expect(wrapper.text()).toContain('admin.accounts.status.paused')
    await wrapper.setProps({ account: { ...account, codex_turn_tickets: [{
      model: 'gpt-6-astra', tibo_routes: [{
        route: 'http', verdict: 'healthy', probes_hour: 1, flips_hour: 0,
        recent_samples: [{ verdict: 'healthy', at: '2026-11-02T10:00:00Z' }],
      }],
    }] } })
    expect(wrapper.text()).toContain('admin.accounts.status.paused')
    expect(wrapper.find('.badge-gray').exists()).toBe(true)
    expect(wrapper.find('.badge-success').exists()).toBe(false)
    wrapper.unmount()
  })

  it('Claude 5 系列模型限流时显示 Opus 和 Sonnet 的短别名', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          extra: {
            model_rate_limits: {
              'claude-opus-5': {
                rate_limited_at: '2026-07-28T00:00:00Z',
                rate_limit_reset_at: '2099-07-28T00:00:00Z'
              },
              'claude-sonnet-5': {
                rate_limited_at: '2026-07-28T00:00:00Z',
                rate_limit_reset_at: '2099-07-28T00:00:00Z'
              },
              'claude-sonnet-5-5': {
                rate_limited_at: '2026-09-28T00:00:00Z',
                rate_limit_reset_at: '2099-09-28T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('COpus5')
    expect(wrapper.text()).toContain('CSon5')
    expect(wrapper.text()).toContain('CSon55')
    expect(wrapper.text()).not.toContain('claude-sonnet-5')
  })

  it.each([
    ['claude-fable-5-2', 'CFable52'],
    ['claude-mythos-5-2', 'CMythos52']
  ])('shows a short rate-limit badge for %s', (model, alias) => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          platform: 'anthropic',
          extra: {
            model_rate_limits: {
              [model]: {
                rate_limited_at: '2026-11-10T00:00:00Z',
                rate_limit_reset_at: '2099-11-10T00:00:00Z'
              }
            }
          }
        })
      },
      global: { stubs: { Icon: true } }
    })
    expect(wrapper.text()).toContain(alias)
    expect(wrapper.text()).not.toContain(model)
  })

  it('Grok 账号额度限流时显示自动恢复时间而非临时不可调度', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 5,
          name: 'grok-free-1',
          platform: 'grok',
          rate_limited_at: '2026-07-11T12:00:00Z',
          rate_limit_reset_at: '2099-07-11T13:00:00Z',
          temp_unschedulable_until: '2099-07-11T12:30:00Z',
          temp_unschedulable_reason: 'legacy grok rate limited'
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.find('.badge-warning').text()).toBe('admin.accounts.status.rateLimited')
    expect(wrapper.text()).toContain('admin.accounts.status.rateLimitedAutoResume')
    expect(wrapper.text()).not.toContain('admin.accounts.status.tempUnschedulable')
  })

  it('模型限流 + overages 启用 + 无 AICredits key → 显示 ⚡ (credits_active)', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 1,
          name: 'ag-1',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('⚡')
    expect(wrapper.text()).toContain('CSon45')
  })

  it('模型限流 + overages 未启用 → 普通限流样式（无 ⚡）', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 2,
          name: 'ag-2',
          extra: {
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('CSon45')
    expect(wrapper.text()).not.toContain('⚡')
  })

  it('AICredits key 生效 → 显示积分已用尽 (credits_exhausted)', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 3,
          name: 'ag-3',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'AICredits': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    expect(wrapper.text()).toContain('admin.accounts.status.creditsExhausted')
  })

  it('模型限流 + overages 启用 + AICredits key 生效 → 普通限流样式（积分耗尽，无 ⚡）', () => {
    const wrapper = mount(AccountStatusIndicator, {
      props: {
        account: makeAccount({
          id: 4,
          name: 'ag-4',
          extra: {
            allow_overages: true,
            model_rate_limits: {
              'claude-sonnet-4-5': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              },
              'AICredits': {
                rate_limited_at: '2026-03-15T00:00:00Z',
                rate_limit_reset_at: '2099-03-15T00:00:00Z'
              }
            }
          }
        })
      },
      global: {
        stubs: {
          Icon: true
        }
      }
    })

    // 模型限流 + 积分耗尽 → 不应显示 ⚡
    expect(wrapper.text()).toContain('CSon45')
    expect(wrapper.text()).not.toContain('⚡')
    // AICredits 积分耗尽状态应显示
    expect(wrapper.text()).toContain('admin.accounts.status.creditsExhausted')
  })
})
