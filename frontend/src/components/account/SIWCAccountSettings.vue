<template>
  <section
    v-if="status?.enabled"
    class="space-y-3 rounded-lg border border-gray-200 p-3 dark:border-dark-600"
    data-testid="siwc-settings"
  >
    <div>
      <h3 class="font-medium">{{ t('admin.accounts.siwc.title') }}</h3>
      <p class="input-hint">{{ t(status.bound ? 'admin.accounts.siwc.bound' : 'admin.accounts.siwc.unbound') }}</p>
    </div>

    <div class="flex flex-wrap items-center gap-2">
      <button type="button" class="btn btn-secondary btn-sm" :disabled="busy" data-testid="siwc-start" @click="start">
        {{ t(status.bound ? 'admin.accounts.siwc.reauthorize' : 'admin.accounts.siwc.authorize') }}
      </button>
      <button
        v-if="status.bound"
        type="button"
        class="btn btn-secondary btn-sm"
        :disabled="busy"
        data-testid="siwc-revoke"
        @click="showRevoke = true"
      >
        {{ t('admin.accounts.siwc.revoke') }}
      </button>
    </div>

    <div v-if="authorizationURL" class="space-y-2">
      <a :href="authorizationURL" target="_blank" rel="noopener noreferrer" class="btn btn-primary btn-sm" data-testid="siwc-open">
        {{ t('admin.accounts.siwc.openAuthorization') }}
      </a>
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
        :disabled="busy"
        data-testid="siwc-callback"
        @keydown.enter.prevent="complete"
      />
      <button
        type="button"
        class="btn btn-secondary btn-sm"
        :disabled="busy || !callback.trim()"
        data-testid="siwc-complete"
        @click="complete"
      >
        {{ t('admin.accounts.siwc.complete') }}
      </button>
    </div>

    <div>
      <label :for="protocolId" class="input-label">{{ t('admin.accounts.siwc.protocol') }}</label>
      <select :id="protocolId" v-model="protocol" class="input" :disabled="busy" data-testid="siwc-protocol">
        <option value="codex">Codex</option>
        <option value="siwc" :disabled="!status.bound">SIWC</option>
      </select>
    </div>

    <fieldset v-if="protocol === 'siwc' && (availableProxies.length || proxyIds.length)" :disabled="busy">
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

    <div class="flex flex-wrap items-center gap-2">
      <button
        type="button"
        class="btn btn-primary btn-sm"
        :disabled="busy || !dirty || (protocol === 'siwc' && !status.bound)"
        data-testid="siwc-save"
        @click="save"
      >
        {{ t('admin.accounts.siwc.save') }}
      </button>
      <button
        v-if="status.bound && status.protocol === 'siwc'"
        type="button"
        class="btn btn-secondary btn-sm"
        :disabled="busy || dirty"
        data-testid="siwc-test"
        @click="test"
      >
        {{ t(testing ? 'admin.accounts.siwc.testing' : 'admin.accounts.siwc.test') }}
      </button>
    </div>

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

const props = defineProps<{ accountId: number; proxies: Proxy[] }>()
const { t } = useI18n()
const maxProxyCount = 32
const callbackId = useId()
const protocolId = useId()
const status = ref<SIWCStatus>()
const protocol = ref<SIWCSettings['protocol']>('codex')
const proxyIds = ref<number[]>([])
const authorizationURL = ref('')
const callback = ref('')
const busy = ref(false)
const error = ref('')
const notice = ref('')
const showRevoke = ref(false)
const testing = ref(false)
const result = ref<SIWCTestResult>()
let controller: AbortController

const availableProxies = computed(() => props.proxies.filter(proxy => proxy.status === 'active' || proxyIds.value.includes(proxy.id)))
const dirty = computed(() => {
  const current = status.value
  if (!current) return false
  const savedProxyIds = current.proxy_ids ?? []
  return protocol.value !== current.protocol ||
    proxyIds.value.length !== savedProxyIds.length ||
    proxyIds.value.some(id => !savedProxyIds.includes(id))
})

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
  }
}

async function run(
  fallbackMessage: string,
  action: (id: number, signal: AbortSignal) => Promise<void>
) {
  if (busy.value) return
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
    callback.value = ''
    const url = new URL(await startSIWCAuthorization(id, signal))
    if (url.origin !== 'https://auth.openai.com' || url.pathname !== '/api/accounts/authorize' ||
        url.hash || url.username || url.password) {
      throw new Error('Invalid authorization URL')
    }
    if (!signal.aborted) authorizationURL.value = url.href
  })
}

function complete() {
  if (!authorizationURL.value || !callback.value.trim()) return
  return run('admin.accounts.siwc.callbackFailed', async (id, signal) => {
    const callbackURL = callback.value.trim()
    authorizationURL.value = ''
    callback.value = ''
    await completeSIWCAuthorization(id, callbackURL, signal)
    const next = await getSIWCStatus(id, signal)
    if (signal.aborted) return
    applyStatus(next)
    notice.value = t('admin.accounts.siwc.authorized')
  })
}

function save() {
  return run('admin.accounts.siwc.saveFailed', async (id, signal) => {
    const next = await saveSIWCSettings(id, { protocol: protocol.value, proxy_ids: [...proxyIds.value] }, signal)
    if (signal.aborted) return
    applyStatus(next)
    notice.value = t('admin.accounts.siwc.saved')
  })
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
  callback.value = ''
  busy.value = false
  error.value = ''
  notice.value = ''
  showRevoke.value = false
  testing.value = false
  result.value = undefined
  void load()
}, { immediate: true })
onBeforeUnmount(() => controller.abort())
</script>
