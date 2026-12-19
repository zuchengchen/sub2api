import { apiClient, buildApiUrl } from '../client'
import { ADMIN_UI_REQUEST_HEADER } from '../adminUIRequest'

export interface SIWCSettings {
  protocol: 'codex' | 'siwc'
  proxy_ids: number[]
}

export interface SIWCStatus extends SIWCSettings {
  bound: boolean
  enabled: boolean
  remote_revocation_confirmed?: boolean
}

export type SIWCTestResult = 'True' | 'False'

export class SIWCTestError extends Error {
  constructor(
    readonly reason: 'eligibility' | 'failed' | 'incomplete',
    readonly status: number
  ) {
    super(reason)
  }
}

const path = (id: number) => '/admin/accounts/' + id + '/siwc'

export async function getSIWCStatus(id: number, signal: AbortSignal): Promise<SIWCStatus> {
  return (await apiClient.get<SIWCStatus>(path(id), { signal })).data
}

export async function startSIWCAuthorization(id: number, signal: AbortSignal): Promise<string> {
  return (await apiClient.post<{ url: string }>(path(id) + '/start', undefined, { signal })).data.url
}

export async function completeSIWCAuthorization(id: number, callback: string, signal: AbortSignal): Promise<SIWCStatus> {
  return (await apiClient.post<SIWCStatus>(path(id) + '/callback', { callback }, { signal, timeout: 45000 })).data
}

export async function saveSIWCSettings(id: number, settings: SIWCSettings, signal: AbortSignal): Promise<SIWCStatus> {
  return (await apiClient.put<SIWCStatus>(path(id), settings, { signal })).data
}

export async function revokeSIWC(id: number, signal: AbortSignal): Promise<SIWCStatus> {
  return (await apiClient.delete<SIWCStatus>(path(id), { signal, timeout: 45000 })).data
}

interface SIWCResponsesEvent {
  type?: string
  code?: string
  error?: { code?: string }
  response?: {
    status?: string
    model?: string
    error?: { code?: string }
    output?: Array<{ type?: string; content?: Array<{ type?: string; text?: string }> }>
  }
}

const eligibilityCode = 'subscription_sharing_user_not_eligible'

function readTestEvent(data: string, status: number): SIWCTestResult | undefined {
  if (!data || data === '[DONE]') return
  const event = JSON.parse(data) as SIWCResponsesEvent
  if (event.type === 'error' || event.type === 'response.failed' || event.type === 'response.incomplete') {
    const code = event.response?.error?.code ?? event.error?.code ?? event.code
    throw new SIWCTestError(code === eligibilityCode ? 'eligibility' : 'failed', status)
  }
  if (event.type !== 'response.completed') return

  const response = event.response
  const output = response?.output
    ?.filter(item => item.type === 'message')
    .flatMap(item => item.content ?? [])
    .filter(part => part.type === 'output_text')
    .map(part => part.text ?? '')
    .join('')
    .trim()
  if (response?.status === 'completed' && response.model === 'gpt-6.3-astra' && (output === 'True' || output === 'False')) {
    return output
  }
  throw new SIWCTestError('incomplete', status)
}

export async function testSIWC(id: number, signal: AbortSignal): Promise<SIWCTestResult> {
  // Use fetch for a streaming POST, following the account test modal.
  const response = await fetch(buildApiUrl(path(id) + '/test'), {
    method: 'POST',
    headers: {
      Authorization: 'Bearer ' + localStorage.getItem('auth_token'),
      [ADMIN_UI_REQUEST_HEADER]: '1',
      Accept: 'text/event-stream'
    },
    signal
  })
  if (!response.ok) {
    const body = await response.json().catch(() => undefined)
    const code = body?.error?.code ?? body?.reason ?? body?.code
    throw new SIWCTestError(code === eligibilityCode ? 'eligibility' : 'failed', response.status)
  }
  if (!response.body || response.status !== 200) throw new SIWCTestError('incomplete', response.status)

  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  let data: string[] = []
  try {
    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      for (let end = buffer.indexOf('\n'); end !== -1; end = buffer.indexOf('\n')) {
        const line = buffer.slice(0, end).replace(/\r$/, '')
        buffer = buffer.slice(end + 1)
        if (line.startsWith('data:')) {
          data.push(line.slice(5).replace(/^ /, ''))
        } else if (!line && data.length) {
          const result = readTestEvent(data.join('\n'), response.status)
          if (result) return result
          data = []
        }
      }
    }
    throw new SIWCTestError('incomplete', response.status)
  } finally {
    await reader.cancel().catch(() => undefined)
    reader.releaseLock()
  }
}
