import { afterEach, describe, expect, it, vi } from 'vitest'

import { testSIWC } from '../admin/siwc'

vi.mock('../client', () => ({
  apiClient: {},
  buildApiUrl: (path: string) => path
}))

const completion = JSON.stringify({
  type: 'response.completed',
  response: {
    status: 'completed',
    model: 'gpt-6.3-astra',
    output: [{ type: 'message', content: [{ type: 'output_text', text: 'True' }] }]
  }
})
const streamResponse = (chunks: string[]) => new Response(new ReadableStream({
  start(controller) {
    for (const chunk of chunks) controller.enqueue(new TextEncoder().encode(chunk))
    controller.close()
  }
}))
const probe = async (response: Response) => {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(response))
  return testSIWC(42, new AbortController().signal)
}

describe('SIWC Tibo response', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('accepts a completed result across chunk boundaries and SSE data lines', async () => {
    const split = completion.indexOf(',"response"')
    await expect(probe(streamResponse([
      'event: response.completed\r\n',
      'data: ' + completion.slice(0, split + 1) + '\r',
      '\ndata: ' + completion.slice(split + 1) + '\r\n\r\n'
    ]))).resolves.toBe('True')
  })

  it('fails if HTTP 200 carries a response.failed event', async () => {
    await expect(probe(streamResponse([
      'data: {"type":"response.failed","response":{"error":{"code":"invalid_prompt"}}}\n\n'
    ]))).rejects.toMatchObject({ reason: 'failed', status: 200 })
  })

  it('fails if the stream ends after a matching delta without completion', async () => {
    await expect(probe(streamResponse([
      'data: {"type":"response.output_text.delta","delta":"True"}\n\n',
      'data: [DONE]\n\n'
    ]))).rejects.toMatchObject({ reason: 'incomplete', status: 200 })
  })

  it('fails if the completed result has a different model', async () => {
    await expect(probe(streamResponse([
      'data: ' + completion.replace('gpt-6.3-astra', 'another-model') + '\n\n'
    ]))).rejects.toMatchObject({ reason: 'incomplete', status: 200 })
  })

  it('classifies the SIWC eligibility response', async () => {
    await expect(probe(new Response(JSON.stringify({
      error: { code: 'subscription_sharing_user_not_eligible' }
    }), { status: 403 }))).rejects.toMatchObject({ reason: 'eligibility', status: 403 })
  })
})
