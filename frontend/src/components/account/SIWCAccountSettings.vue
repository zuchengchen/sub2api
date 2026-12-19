<template>
  <p v-if="loading" role="status" class="text-sm">{{ t('admin.accounts.siwc.loading') }}</p>
  <section
    v-if="status?.enabled"
    class="space-y-3 rounded-lg border border-gray-200 p-3 dark:border-dark-600"
    data-testid="siwc-settings"
  >
    <div>
      <h3 class="font-medium">{{ t('admin.accounts.siwc.title') }}</h3>
      <p role="status" class="input-hint" data-testid="siwc-binding-status">
        {{ t(status.bound ? 'admin.accounts.siwc.bound' : 'admin.accounts.siwc.unbound') }}
      </p>
    </div>

    <div>
      <label :for="protocolId" class="input-label">{{ t('admin.accounts.siwc.protocol') }}</label>
      <select :id="protocolId" v-model="protocol" class="input" :disabled="locked" data-testid="siwc-protocol">
        <option value="codex">Codex</option>
        <option value="siwc" :disabled="!status.bound">SIWC API</option>
      </select>
      <p v-if="protocol !== status.protocol" class="input-hint" data-testid="siwc-saved-protocol">
        {{ t('admin.accounts.siwc.savedProtocol', { protocol: status.protocol === 'siwc' ? 'SIWC API' : 'Codex' }) }}
      </p>
    </div>

    <div class="flex flex-wrap items-center gap-2">
      <button type="button" class="btn btn-secondary btn-sm" :disabled="locked" data-testid="siwc-start" @click="start">
        {{ t(status.bound ? 'admin.accounts.siwc.reauthorize' : 'admin.accounts.siwc.authorize') }}
      </button>
      <button
        v-if="status.bound"
        type="button"
        class="btn btn-secondary btn-sm"
        :disabled="locked"
        data-testid="siwc-revoke"
        @click="showRevoke = true"
      >
        {{ t('admin.accounts.siwc.revoke') }}
      </button>
    </div>

    <div v-if="authorizationURL" class="space-y-2">
      <div class="flex flex-wrap items-center gap-2">
        <a :href="authorizationURL" target="_blank" rel="noopener noreferrer" class="btn btn-primary btn-sm" data-testid="siwc-open">
          {{ t('admin.accounts.siwc.openAuthorization') }}
        </a>
        <button type="button" class="btn btn-secondary btn-sm" :disabled="locked" data-testid="siwc-copy" @click="copyAuthorization">
          {{ t('admin.accounts.siwc.copyAuthorization') }}
        </button>
      </div>
      <label :for="authorizationId" class="input-label">{{ t('admin.accounts.siwc.authorizationLink') }}</label>
      <input
        :id="authorizationId"
        :value="authorizationURL"
        type="text"
        class="input"
        readonly
        data-testid="siwc-authorization-url"
        @focus="($event.target as HTMLInputElement).select()"
      />
      <p v-if="copyFeedback" role="status" class="input-hint" data-testid="siwc-copy-feedback">
        {{ t(copyFeedback === 'copied' ? 'admin.accounts.siwc.linkCopied' : 'admin.accounts.siwc.copyManually') }}
      </p>
      <p class="input-hint">{{ t('admin.accounts.siwc.callbackHint') }}</p>
      <label :for="callbackId" class="input-label">{{ t('admin.accounts.siwc.callback') }}</label>
      <input
        :id="callbackId"
        v-model="callback"
        type="text"
        class="input"
        autocomplete="off"
        autocapitalize="off"
        spellcheck="false"
        :disabled="locked"
        data-testid="siwc-callback"
        @keydown.enter.prevent="complete"
      />
      <button
        type="button"
        class="btn btn-secondary btn-sm"
        :disabled="locked || !callback.trim()"
        data-testid="siwc-complete"
        @click="complete"
      >
        {{ t('admin.accounts.siwc.complete') }}
      </button>
    </div>

    <fieldset v-if="protocol === 'siwc' && (availableProxies.length || proxyIds.length)" :disabled="locked">
      <legend class="input-label">{{ t('admin.accounts.siwc.proxies') }}</legend>
      <p class="input-hint">{{ t('admin.accounts.siwc.proxyHint') }}</p>
      <div class="mt-2 grid max-h-40 gap-2 overflow-y-auto sm:grid-cols-2">
        <label v-for="proxy in availableProxies" :key="proxy.id" class="flex items-center gap-2 text-sm">
          <input
            v-model="proxyIds"
            type="checkbox"
            :value="proxy.id"
            :disabled="!proxyIds.includes(proxy.id) && (proxy.status !== 'active' || proxyIds.length >= maxProxyCount)"
          />
          {{ proxy.name }}
        </label>
      </div>
      <button v-if="proxyIds.length" type="button" class="btn btn-secondary btn-sm mt-2" @click="proxyIds = []">
        {{ t('admin.accounts.siwc.useAccountProxy') }}
      </button>
    </fieldset>

    <button
      v-if="status.bound && status.protocol === 'siwc'"
      type="button"
      class="btn btn-secondary btn-sm"
      :disabled="locked || dirty"
      data-testid="siwc-test"
      @click="test"
    >
      {{ t(testing ? 'admin.accounts.siwc.testing' : 'admin.accounts.siwc.test') }}
    </button>

    <p v-if="notice" role="status" class="text-sm">{{ notice }}</p>
    <p v-if="result" role="status" class="text-sm" data-testid="siwc-test-result">
      {{ t('admin.accounts.siwc.testResult', { result }) }}
    </p>
    <ConfirmDialog
      :show="showRevoke"
      :title="t('admin.accounts.siwc.revoke')"
      :message="t('admin.accounts.siwc.revokeConfirm')"
      :confirm-text="t('admin.accounts.siwc.revoke')"
      danger
      @cancel="showRevoke = false"
      @confirm="revoke"
    />
  </section>
  <p v-if="error" role="alert" class="text-sm text-red-600 dark:text-red-400">{{ error }}</p>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, useId, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  completeSIWCAuthorization,
  getSIWCStatus,
  revokeSIWC,
  saveSIWCSettings,
  SIWCTestError,
  startSIWCAuthorization,
  testSIWC,
  type SIWCSettings,
  type SIWCStatus,
  type SIWCTestResult
} from '@/api/admin/siwc'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import type { Proxy } from '@/types'

const props = defineProps<{ accountId: number; proxies: Proxy[]; saving?: boolean }>()
const { t } = useI18n()
const maxProxyCount = 32
const callbackId = useId()
const protocolId = useId()
const authorizationId = useId()
const status = ref<SIWCStatus>()
const protocol = ref<SIWCSettings['protocol']>('codex')
const proxyIds = ref<number[]>([])
const authorizationURL = ref('')
const copyFeedback = ref<'copied' | 'manual'>()
const callback = ref('')
const loading = ref(true)
const busy = ref(false)
const error = ref('')
const notice = ref('')
const showRevoke = ref(false)
const testing = ref(false)
const result = ref<SIWCTestResult>()
let controller: AbortController

const availableProxies = computed(() => props.proxies.filter(proxy => proxy.status === 'active' || proxyIds.value.includes(proxy.id)))
const draft = computed<SIWCSettings>(() => ({ protocol: protocol.value, proxy_ids: proxyIds.value }))
const dirty = computed(() => Boolean(status.value && !sameSettings(draft.value, status.value)))
const locked = computed(() => busy.value || props.saving)
const submitBlocked = computed(() => busy.value || showRevoke.value ||
  (dirty.value && protocol.value === 'siwc' && !status.value?.bound))

function sameSettings(left: SIWCSettings, right: SIWCSettings) {
  const savedProxyIds = right.proxy_ids ?? []
  return left.protocol === right.protocol &&
    left.proxy_ids.length === savedProxyIds.length &&
    left.proxy_ids.every((id, index) => id === savedProxyIds[index])
}

function applyStatus(next: SIWCStatus) {
  status.value = next
  protocol.value = next.protocol
  proxyIds.value = [...(next.proxy_ids ?? [])]
}

async function load() {
  const { signal } = controller
  try {
    const next = await getSIWCStatus(props.accountId, signal)
    if (!signal.aborted) applyStatus(next)
  } catch (cause: unknown) {
    if (!signal.aborted && (cause as { status?: number })?.status !== 404) {
      error.value = t('admin.accounts.siwc.loadFailed')
    }
  } finally {
    if (!signal.aborted) loading.value = false
  }
}

async function run(
  fallbackMessage: string,
  action: (id: number, signal: AbortSignal) => Promise<void>
) {
  if (locked.value) return
  const { signal } = controller
  busy.value = true
  error.value = ''
  notice.value = ''
  result.value = undefined
  try {
    await action(props.accountId, signal)
  } catch (cause: unknown) {
    if (signal.aborted) return
    if (cause instanceof SIWCTestError) {
      if (cause.reason === 'eligibility') error.value = t('admin.accounts.siwc.testIneligible')
      else if (cause.reason === 'incomplete') error.value = t('admin.accounts.siwc.testIncomplete')
      else error.value = t('admin.accounts.siwc.testFailed', { status: cause.status })
    } else {
      error.value = t(fallbackMessage)
    }
  } finally {
    if (!signal.aborted) busy.value = false
  }
}

function start() {
  return run('admin.accounts.siwc.startFailed', async (id, signal) => {
    authorizationURL.value = ''
    copyFeedback.value = undefined
    callback.value = ''
    const url = new URL(await startSIWCAuthorization(id, signal))
    if (url.origin !== 'https://auth.openai.com' || url.pathname !== '/api/accounts/authorize' ||
        url.hash || url.username || url.password) {
      throw new Error('Invalid authorization URL')
    }
    if (!signal.aborted) authorizationURL.value = url.href
  })
}

async function copyAuthorization() {
  const { signal } = controller
  const url = authorizationURL.value
  copyFeedback.value = undefined
  let copied = false
  try {
    await navigator.clipboard.writeText(url)
    copied = true
  } catch {
    // The read-only field is available for manual copying.
  }
  if (!signal.aborted && authorizationURL.value === url) {
    copyFeedback.value = copied ? 'copied' : 'manual'
  }
}

function complete() {
  if (!authorizationURL.value || !callback.value.trim()) return
  return run('admin.accounts.siwc.callbackFailed', async (id, signal) => {
    const callbackURL = callback.value.trim()
    authorizationURL.value = ''
    callback.value = ''
    const next = await completeSIWCAuthorization(id, callbackURL, signal)
    if (signal.aborted) return
    if (dirty.value) status.value = next
    else applyStatus(next)
    notice.value = t('admin.accounts.siwc.authorized')
  })
}

async function saveForAccount(id: number): Promise<boolean> {
  const { signal } = controller
  if (id !== props.accountId || signal.aborted) return false
  if (!dirty.value) return true

  busy.value = true
  error.value = ''
  notice.value = ''
  result.value = undefined
  const settings = { protocol: protocol.value, proxy_ids: [...proxyIds.value] }
  try {
    let next: SIWCStatus
    try {
      next = await saveSIWCSettings(id, settings, signal)
    } catch {
      if (signal.aborted) return false
      next = await getSIWCStatus(id, signal)
    }
    if (signal.aborted) return false
    if (sameSettings(settings, next) && (settings.protocol !== 'siwc' || next.bound)) {
      applyStatus(next)
      return true
    }
    status.value = next
    error.value = t('admin.accounts.siwc.partialSave')
  } catch {
    if (!signal.aborted) error.value = t('admin.accounts.siwc.saveUnconfirmed')
  } finally {
    if (!signal.aborted) busy.value = false
  }
  return false
}

function revoke() {
  showRevoke.value = false
  return run('admin.accounts.siwc.revokeFailed', async (id, signal) => {
    authorizationURL.value = ''
    callback.value = ''
    const next = await revokeSIWC(id, signal)
    if (signal.aborted) return
    applyStatus(next)
    notice.value = t(next.remote_revocation_confirmed === false
      ? 'admin.accounts.siwc.localRevocation'
      : 'admin.accounts.siwc.revoked')
  })
}

function test() {
  return run('admin.accounts.siwc.testUnavailable', async (id, signal) => {
    testing.value = true
    try {
      const answer = await testSIWC(id, signal)
      if (!signal.aborted) result.value = answer
    } finally {
      if (!signal.aborted) testing.value = false
    }
  })
}

watch(() => props.accountId, () => {
  controller?.abort()
  controller = new AbortController()
  status.value = undefined
  protocol.value = 'codex'
  proxyIds.value = []
  authorizationURL.value = ''
  copyFeedback.value = undefined
  callback.value = ''
  loading.value = true
  busy.value = false
  error.value = ''
  notice.value = ''
  showRevoke.value = false
  testing.value = false
  result.value = undefined
  void load()
}, { immediate: true })
onBeforeUnmount(() => controller.abort())

defineExpose({ submitBlocked, saveForAccount })
</script>
