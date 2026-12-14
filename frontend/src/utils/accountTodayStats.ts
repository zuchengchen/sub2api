import type { Account } from '@/types'
import { isMultiProtocolApiKeyPlatform } from '@/components/account/credentialsBuilder'

/** Matches AccountUsageCell's non-window branch, which embeds today's stats. */
export function accountUsageShowsTodayStats(account: Pick<Account, 'platform' | 'type'>): boolean {
  // Ollama Cloud embeds its own usage state and eligibility reason alongside today's stats.
  if (account.platform === 'ollama_cloud' && account.type === 'apikey') return true
  return !isMultiProtocolApiKeyPlatform(account.platform) &&
    !(account.platform === 'openai' && account.type === 'apikey') &&
    account.type !== 'oauth' && account.type !== 'setup-token'
}
