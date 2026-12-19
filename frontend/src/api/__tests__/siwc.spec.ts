import { beforeEach, describe, expect, it, vi } from 'vitest'
import { authorizeSIWC, completeSIWC, getSIWCStatus, loginSIWCWithSavedCredentials } from '../admin/siwc'

const { get, post } = vi.hoisted(() => ({ get: vi.fn(), post: vi.fn() }))
vi.mock('../client', () => ({ apiClient: { get, post } }))

describe('SIWC account authorization API', () => {
  beforeEach(() => vi.resetAllMocks())

  it('loads the existing grant and starts a browser authorization for that account', async () => {
    const status = { bound: true, enabled: false }
    const authorization = { auth_url: 'https://auth.openai.com/api/accounts/authorize', session_id: 'test-session' }
    get.mockResolvedValueOnce({ data: status })
    post.mockResolvedValueOnce({ data: authorization })
    await expect(getSIWCStatus(42)).resolves.toEqual(status)
    await expect(authorizeSIWC(42)).resolves.toEqual(authorization)
    expect(get).toHaveBeenCalledWith('/admin/accounts/42/siwc')
    expect(post).toHaveBeenCalledWith('/admin/accounts/42/siwc/authorize')
  })

  it('submits only the callback information or SIWC profile to the matching routes', async () => {
    const callback = 'http://127.0.0.1:1455/auth/callback?code=offline'
    await completeSIWC(42, 'test-session', callback)
    await loginSIWCWithSavedCredentials(42)
    expect(post.mock.calls).toEqual([
      ['/admin/accounts/42/siwc/callback', { session_id: 'test-session', callback_url: callback }],
      ['/admin/accounts/42/openai-reauth', { oauth_profile: 'siwc' }]
    ])
  })
})
