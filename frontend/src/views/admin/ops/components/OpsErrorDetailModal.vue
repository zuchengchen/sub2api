<template>
  <BaseDialog :show="show" :title="title" width="full" :close-on-click-outside="true" @close="close">
    <div v-if="loading" class="flex items-center justify-center py-16">
      <div class="flex flex-col items-center gap-3">
        <div class="h-8 w-8 animate-spin rounded-full border-b-2 border-primary-600"></div>
        <div class="text-sm font-medium text-gray-500 dark:text-gray-400">{{ t('admin.ops.errorDetail.loading') }}</div>
      </div>
    </div>

    <div v-else-if="!detail" class="py-10 text-center text-sm text-gray-500 dark:text-gray-400">
      {{ emptyText }}
    </div>

    <div v-else class="space-y-6 p-6">
      <!-- Summary -->
      <div class="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.requestId') }}</div>
          <div class="mt-1 break-all font-mono text-sm font-medium text-gray-900 dark:text-white">
            {{ requestId || '—' }}
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.time') }}</div>
          <div class="mt-1 text-sm font-medium text-gray-900 dark:text-white">
            {{ formatDateTime(detail.created_at) }}
          </div>
        </div>

        <div
          v-if="!isUpstreamError(detail) || (errorType !== 'upstream' && (detail.user_email || detail.user_id != null))"
          class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900"
        >
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">
            {{ t('admin.ops.errorDetail.user') }}
          </div>
          <div class="mt-1 text-sm font-medium text-gray-900 dark:text-white">
            {{ detail.user_email || (detail.user_id != null ? String(detail.user_id) : '—') }}
          </div>
        </div>

        <div v-if="isUpstreamError(detail)" class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.account') }}</div>
          <div class="mt-1 text-sm font-medium text-gray-900 dark:text-white">
            {{ detail.account_name || (detail.account_id != null ? String(detail.account_id) : '—') }}
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.platform') }}</div>
          <div class="mt-1 text-sm font-medium text-gray-900 dark:text-white">
            {{ detail.platform || '—' }}
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.group') }}</div>
          <div class="mt-1 text-sm font-medium text-gray-900 dark:text-white">
            {{ detail.group_name || (detail.group_id != null ? String(detail.group_id) : '—') }}
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.model') }}</div>
          <div class="mt-1 text-sm font-medium text-gray-900 dark:text-white">
            <template v-if="hasModelMapping(detail)">
              <span class="font-mono">{{ detail.requested_model }}</span>
              <span class="mx-1 text-gray-400">→</span>
              <span class="font-mono text-primary-600 dark:text-primary-400">{{ detail.upstream_model }}</span>
            </template>
            <template v-else>
              {{ displayModel(detail) || '—' }}
            </template>
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.inboundEndpoint') }}</div>
          <div class="mt-1 break-all font-mono text-sm font-medium text-gray-900 dark:text-white">
            {{ detail.inbound_endpoint || '—' }}
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.upstreamEndpoint') }}</div>
          <div class="mt-1 break-all font-mono text-sm font-medium text-gray-900 dark:text-white">
            {{ detail.upstream_endpoint || '—' }}
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.finalRequestStatus') }}</div>
          <div class="mt-1">
            <span :class="['inline-flex items-center rounded-lg px-2 py-1 text-xs font-black ring-1 ring-inset shadow-sm', statusClass]">
              {{ finalRequestStatusCode(detail) }}
            </span>
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.upstreamStatus') }}</div>
          <div class="mt-1">
            <span :class="['inline-flex items-center rounded-lg px-2 py-1 text-xs font-black ring-1 ring-inset shadow-sm', upstreamStatusClass]">
              {{ detail.upstream_status_code ?? '—' }}
            </span>
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.requestType') }}</div>
          <div class="mt-1 text-sm font-medium text-gray-900 dark:text-white">
            {{ formatRequestTypeLabel(detail.request_type) }}
          </div>
        </div>

        <div class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.message') }}</div>
          <div class="mt-1 break-words text-sm font-medium text-gray-900 dark:text-white" :title="rootCauseMessage">
            {{ rootCauseMessage || '—' }}
          </div>
        </div>

        <div v-if="detail.api_key_prefix" class="rounded-xl bg-gray-50 p-4 dark:bg-dark-900">
          <div class="text-xs font-bold uppercase tracking-wider text-gray-400">{{ t('admin.ops.errorDetail.apiKeyPrefix') }}</div>
          <div class="mt-1 font-mono text-sm font-medium text-gray-900 dark:text-white">
            {{ detail.api_key_prefix }}
          </div>
        </div>

      </div>

      <div v-if="detail.message && detail.message !== rootCauseMessage" class="text-sm text-gray-900 dark:text-dark-100">
        <div class="font-medium text-gray-500 dark:text-dark-400">{{ t('admin.ops.errorDetail.requestOutcome') }}</div>
        <p class="mt-1 break-words">{{ detail.message }}</p>
      </div>

      <div v-if="rootCauseMessage" class="rounded-xl bg-amber-50 p-6 dark:bg-amber-900/10">
        <h3 class="text-sm font-black uppercase tracking-wider text-amber-900 dark:text-amber-200">{{ t('admin.ops.errorDetail.rootCause') }}</h3>
        <div class="mt-3 break-words text-sm font-medium text-amber-900 dark:text-amber-100">{{ rootCauseMessage }}</div>
      </div>

      <!-- 身份上报请求头：账号请求头覆写变量实际发给上游的值 -->
      <div
        v-if="reportedHeaderGroups.length"
        class="rounded-xl bg-gray-50 p-6 dark:bg-dark-900"
        data-testid="error-detail-reported-headers"
      >
        <h3 class="text-sm font-black uppercase tracking-wider text-gray-900 dark:text-white">{{ t('admin.ops.errorDetail.reportedHeaders.title') }}</h3>
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.ops.errorDetail.reportedHeaders.hint') }}</p>
        <div class="mt-4 space-y-3">
          <div
            v-for="group in reportedHeaderGroups"
            :key="group.key"
            class="overflow-hidden rounded-xl border border-gray-200 bg-white dark:border-dark-700 dark:bg-dark-800"
          >
            <div
              v-if="group.accountName || group.accountId != null"
              class="flex items-center gap-2 border-b border-gray-100 px-4 py-2 text-xs dark:border-dark-700"
            >
              <span class="text-gray-400">{{ t('admin.ops.errorDetail.account') }}</span>
              <span class="font-medium text-gray-900 dark:text-white">{{ group.accountName || '—' }}</span>
              <span v-if="group.accountId != null" class="font-mono text-gray-400">#{{ group.accountId }}</span>
            </div>
            <div class="divide-y divide-gray-100 dark:divide-dark-700">
              <div
                v-for="header in group.headers"
                :key="header.name"
                class="flex items-center gap-3 px-4 py-2"
              >
                <span class="w-2/5 min-w-0 flex-shrink-0 break-all font-mono text-xs text-gray-500 dark:text-gray-400 sm:w-1/3">{{ header.name }}</span>
                <span class="min-w-0 flex-1 break-all font-mono text-sm font-medium text-gray-900 dark:text-white">{{ header.value }}</span>
                <button
                  type="button"
                  class="flex-shrink-0 rounded-md px-2 py-1 text-[10px] font-bold text-primary-700 transition-colors hover:bg-primary-50 dark:text-primary-200 dark:hover:bg-dark-700"
                  @click="copyReportedHeader(header.name, header.value)"
                >
                  {{ t('admin.ops.errorDetail.reportedHeaders.copy') }}
                </button>
              </div>
            </div>
          </div>
        </div>
      </div>

      <div v-if="wsRecoveries.length" class="rounded-xl bg-gray-50 p-6 dark:bg-dark-900">
        <h3 class="text-sm font-bold text-gray-900 dark:text-white">{{ t('admin.ops.errorDetail.recovery.title') }}</h3>
        <div v-for="item in wsRecoveries" :key="item.index" class="mt-2 text-sm text-gray-700 dark:text-gray-200">
          {{ t('admin.ops.errorDetail.recovery.' + item.cause) }}
          <span v-if="item.probe"> · {{ t('admin.ops.errorDetail.recovery.probe') }}</span>
          <span v-if="item.delay"> · {{ t('admin.ops.errorDetail.recovery.delay', { ms: item.delay }) }}</span>
          <span v-if="item.reason"> · {{ t('admin.ops.errorDetail.recovery.' + item.reason) }}</span>
        </div>
      </div>

      <div v-if="overloadDecisions.length" class="rounded-xl bg-gray-50 p-6 dark:bg-dark-900">
        <h3 class="text-sm font-bold text-gray-900 dark:text-white">{{ t('admin.ops.errorDetail.overload.title') }}</h3>
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.ops.errorDetail.overload.hint') }}</p>
        <div v-for="(item, index) in overloadDecisions" :key="index" class="mt-3 space-y-1 text-sm text-gray-700 dark:text-gray-200">
          <div class="font-semibold">
            <span v-if="item.turn">{{ t('admin.ops.errorDetail.overload.turn', { n: item.turn }) }} · </span>
            <span v-if="item.attempt">{{ t('admin.ops.errorDetail.overload.attempt', { n: item.attempt }) }} · </span>
            {{ t('admin.ops.errorDetail.overload.' + item.terminal) }}
          </div>
          <div>
            {{ t('admin.ops.errorDetail.overload.' + item.source) }} ·
            {{ t('admin.ops.errorDetail.overload.' + item.decision) }} ·
            {{ t('admin.ops.errorDetail.overload.' + (item.output ? 'partial' : 'empty')) }}
            <span v-if="item.outcome"> · {{ t(`admin.ops.errorDetail.overload.result_${item.outcome}`) }}</span>
          </div>
          <div v-if="item.ledger">
            {{ t(`admin.ops.errorDetail.overload.ledger_${item.ledger.state}`) }}
            <span v-if="item.ledger.recorded_cost"> · {{ t('admin.ops.errorDetail.overload.cost') }} {{ item.ledger.recorded_cost }}</span>
          </div>
          <div v-if="item.review" class="font-semibold text-amber-700 dark:text-amber-400">{{ t('admin.ops.errorDetail.overload.review') }}</div>
          <code v-if="item.digest" class="block break-all text-xs text-gray-500 dark:text-gray-400">SHA-256 {{ item.digest }}</code>
        </div>
      </div>

      <div class="rounded-xl bg-gray-50 p-6 dark:bg-dark-900">
        <h3 class="text-sm font-black uppercase tracking-wider text-gray-900 dark:text-white">{{ t('admin.ops.errorDetail.diagnosticPayloads') }}</h3>
        <div v-if="!diagnosticPayloadSections.length" class="mt-4 text-sm text-gray-500 dark:text-gray-400">{{ t('common.noData') }}</div>
        <div v-else class="mt-4 space-y-4">
          <div v-for="section in diagnosticPayloadSections" :key="section.key">
            <div class="mb-2 text-xs font-bold uppercase tracking-wider text-gray-500 dark:text-gray-400">{{ diagnosticPayloadLabel(section.key) }}</div>
            <pre class="max-h-[520px] overflow-auto rounded-xl border border-gray-200 bg-white p-4 text-xs text-gray-800 dark:border-dark-700 dark:bg-dark-800 dark:text-gray-100"><code>{{ prettyJSON(section.value) }}</code></pre>
          </div>
        </div>
      </div>

      <!-- Upstream errors list (only for request errors) -->
      <div v-if="showUpstreamList" class="rounded-xl bg-gray-50 p-6 dark:bg-dark-900">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <h3 class="text-sm font-black uppercase tracking-wider text-gray-900 dark:text-white">{{ t('admin.ops.errorDetails.upstreamErrors') }}</h3>
          <div class="text-xs text-gray-500 dark:text-gray-400" v-if="correlatedUpstreamLoading">{{ t('common.loading') }}</div>
        </div>

        <div v-if="!correlatedUpstreamLoading && !correlatedUpstreamErrors.length" class="mt-3 text-sm text-gray-500 dark:text-gray-400">
          {{ t('common.noData') }}
        </div>

        <div v-else class="mt-4 space-y-3">
          <div
            v-for="(ev, idx) in correlatedUpstreamErrors"
            :key="ev.id"
            class="rounded-xl border border-gray-200 bg-white p-4 dark:border-dark-700 dark:bg-dark-800"
          >
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="text-xs font-black text-gray-900 dark:text-white">
                #{{ idx + 1 }}
                <span v-if="ev.type" class="ml-2 rounded-md bg-gray-100 px-2 py-0.5 font-mono text-[10px] font-bold text-gray-700 dark:bg-dark-700 dark:text-gray-200">{{ ev.type }}</span>
              </div>
              <div class="flex items-center gap-2">
                <div class="font-mono text-xs text-gray-500 dark:text-gray-400">
                  {{ ev.status_code ?? '—' }}
                </div>
                <button
                  type="button"
                  class="inline-flex items-center gap-1.5 rounded-md px-1.5 py-1 text-[10px] font-bold text-primary-700 hover:bg-primary-50 disabled:cursor-not-allowed disabled:opacity-60 dark:text-primary-200 dark:hover:bg-dark-700"
                  :disabled="!getUpstreamResponsePreview(ev)"
                  :title="getUpstreamResponsePreview(ev) ? '' : t('common.noData')"
                  @click="toggleUpstreamDetail(ev.id)"
                >
                  <Icon
                    :name="expandedUpstreamDetailIds.has(ev.id) ? 'chevronDown' : 'chevronRight'"
                    size="xs"
                    :stroke-width="2"
                  />
                  <span>
                    {{
                      expandedUpstreamDetailIds.has(ev.id)
                        ? t('admin.ops.errorDetail.responsePreview.collapse')
                        : t('admin.ops.errorDetail.responsePreview.expand')
                    }}
                  </span>
                </button>
              </div>
            </div>

            <div class="mt-3 grid grid-cols-1 gap-2 text-xs text-gray-600 dark:text-gray-300 sm:grid-cols-2">
              <div>
                <span class="text-gray-400">{{ t('admin.ops.errorDetail.upstreamEvent.status') }}:</span>
                <span class="ml-1 font-mono">{{ ev.status_code ?? '—' }}</span>
              </div>
              <div>
                <span class="text-gray-400">{{ t('admin.ops.errorDetail.upstreamEvent.requestId') }}:</span>
                <span class="ml-1 font-mono">{{ ev.request_id || ev.client_request_id || '—' }}</span>
              </div>
            </div>

            <div v-if="ev.message" class="mt-3 break-words text-sm font-medium text-gray-900 dark:text-white">{{ ev.message }}</div>

            <pre
              v-if="expandedUpstreamDetailIds.has(ev.id)"
              class="mt-3 max-h-[240px] overflow-auto rounded-xl border border-gray-200 bg-gray-50 p-3 text-xs text-gray-800 dark:border-dark-700 dark:bg-dark-900 dark:text-gray-100"
            ><code>{{ prettyJSON(getUpstreamResponsePreview(ev)) }}</code></pre>
          </div>
        </div>
      </div>
    </div>
    <template v-if="backToList" #footer>
      <button
        type="button"
        class="btn btn-secondary"
        data-testid="error-detail-back-to-list"
        @click="goBack"
      >
        {{ t('admin.ops.errorDetail.backToList') }}
      </button>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import Icon from '@/components/icons/Icon.vue'
import { useAppStore } from '@/stores'
import { opsAPI, type OpsErrorDetail } from '@/api/admin/ops'
import { finalRequestStatusCode } from '@/utils/errorBadges'
import { formatDateTime } from '@/utils/format'
import { useClipboard } from '@/composables/useClipboard'
import { extractReportedHeaderGroups, resolveUpstreamPayload } from '../utils/errorDetailResponse'

interface Props {
  show: boolean
  errorId: number | null
  errorType?: 'request' | 'upstream'
  backToList?: boolean
}

interface Emits {
  (e: 'update:show', value: boolean): void
  (e: 'back'): void
}

const props = defineProps<Props>()
const emit = defineEmits<Emits>()

const { t } = useI18n()
const appStore = useAppStore()

const loading = ref(false)
const detail = ref<OpsErrorDetail | null>(null)

const showUpstreamList = computed(() => props.errorType === 'request')

const requestId = computed(() => detail.value?.request_id || detail.value?.client_request_id || '')

type DiagnosticPayloadKey = 'client' | 'upstream_message' | 'upstream_detail' | 'upstream_events'

const rootCauseMessage = computed(() => {
  const current = detail.value
  if (!current) return ''
  for (const candidate of [current.upstream_error_message, current.upstream_error_detail, current.message, current.error_body]) {
    const value = meaningfulPayload(candidate)
    if (value) return value
  }
  return ''
})

const attempts = computed(() => {
  try {
    const records: unknown = JSON.parse(detail.value?.upstream_errors || '[]')
    return Array.isArray(records) ? records : []
  } catch {
    return []
  }
})

const wsRecoveries = computed(() => attempts.value.flatMap((event, index) => {
  const ws = event?.ws_recovery
  if (!ws || !['ws_edge_handshake', 'ws_edge_cooldown', 'ws_edge_probe_pending', 'ws_edge_confirmation_timeout', 'ws_edge_confirmation_pending'].includes(ws.cause)) return []
  const denied = ['unscoped', 'upstream_retry_after', 'confirmation_required', 'replay_unsafe', 'account_ineligible',
    'continuation', 'prewarm', 'retry_or_preconnect', 'bridge_disabled', 'tool_history', 'unproven_history',
    'protocol_mismatch', 'execution_evidence', 'budget_exhausted']
  const httpStatus = ws.cause === 'ws_edge_handshake' &&
    ['unscoped', 'observed', 'cooldown_started', 'ignored'].includes(ws.http_backoff)
    ? 'http_backoff_' + ws.http_backoff
    : ''
  return [{
    index, cause: ws.cause, probe: ws.probe === true,
    delay: Number.isSafeInteger(ws.retry_after_ms) && ws.retry_after_ms > 0 ? ws.retry_after_ms : null,
    reason: httpStatus || (denied.includes(ws.bridge_denied) ? ws.bridge_denied : '')
  }]
}))

// Forwarding decisions and durable ledger observations are independent.
const overloadDecisions = computed(() => attempts.value.flatMap((event, index) => {
  const billing = event?.billing
  if (!billing || typeof billing.effective_output !== 'boolean') return []
  if (!['overload', 'upstream_truncated', 'upstream_reset', 'upstream_timeout', 'upstream_read_error', 'client_cancel', 'upstream_failure'].includes(billing.terminal)) return []
  if (!['upstream', 'upstream_zero', 'absent', 'invalid', 'estimated'].includes(billing.usage_source)) return []
  if (!['skip_estimate', 'metered', 'preserve_partial', 'preserve_existing'].includes(billing.decision)) return []
  const digest = billing.usage_request_id_sha256
  const ledger = detail.value?.billing_checks?.find(check => check.event === index)
  return [{
    terminal: billing.terminal, source: billing.usage_source, decision: billing.decision, output: billing.effective_output,
    turn: Number.isSafeInteger(billing.turn) && billing.turn > 0 ? billing.turn : null,
    attempt: Number.isSafeInteger(billing.attempt) && billing.attempt > 0 ? billing.attempt : null,
    digest: typeof digest === 'string' && /^[a-f0-9]{64}$/.test(digest) ? digest : '',
    outcome: ['not_submitted', 'partial', 'unknown'].includes(billing.outcome) ? billing.outcome : '',
    review: billing.review_required === true || (billing.outcome === 'partial' && (!ledger || ledger.state === 'no_record')),
    ledger
  }]
}))

const diagnosticPayloadSections = computed(() => {
  const current = detail.value
  if (!current) return []
  const candidates: Array<{ key: DiagnosticPayloadKey; value: string }> = [
    { key: 'client', value: meaningfulPayload(current.error_body) },
    { key: 'upstream_message', value: meaningfulPayload(current.upstream_error_message) },
    { key: 'upstream_detail', value: meaningfulPayload(current.upstream_error_detail) },
    { key: 'upstream_events', value: meaningfulPayload(current.upstream_errors) }
  ]
  return candidates.filter((section, index, all) => {
    return section.value && all.findIndex(candidate => candidate.value === section.value) === index
  })
})

const { copyToClipboard } = useClipboard()

const reportedHeaderGroups = computed(() => extractReportedHeaderGroups(detail.value?.upstream_errors))

function copyReportedHeader(name: string, value: string) {
  void copyToClipboard(`${name}: ${value}`, t('admin.ops.errorDetail.reportedHeaders.copied'))
}

function meaningfulPayload(candidate: unknown): string {
  const value = String(candidate || '').trim()
  if (!value || value === '[]' || value === '{}' || value.toLowerCase() === 'null') return ''
  return value
}

function diagnosticPayloadLabel(key: DiagnosticPayloadKey): string {
  return t(`admin.ops.errorDetail.payloads.${key}`)
}

const title = computed(() => {
  if (!props.errorId) return t('admin.ops.errorDetail.title')
  return t('admin.ops.errorDetail.titleWithId', { id: String(props.errorId) })
})

const emptyText = computed(() => t('admin.ops.errorDetail.noErrorSelected'))

function isUpstreamError(d: OpsErrorDetail | null): boolean {
  if (!d) return false
  const phase = String(d.phase || '').toLowerCase()
  const owner = String(d.error_owner || '').toLowerCase()
  return phase === 'upstream' && owner === 'provider'
}

function formatRequestTypeLabel(type: number | null | undefined): string {
  switch (type) {
    case 1: return t('admin.ops.errorDetail.requestTypeSync')
    case 2: return t('admin.ops.errorDetail.requestTypeStream')
    case 3: return t('admin.ops.errorDetail.requestTypeWs')
    default: return t('admin.ops.errorDetail.requestTypeUnknown')
  }
}

function hasModelMapping(d: OpsErrorDetail | null): boolean {
  if (!d) return false
  const requested = String(d.requested_model || '').trim()
  const upstream = String(d.upstream_model || '').trim()
  return !!requested && !!upstream && requested !== upstream
}

function displayModel(d: OpsErrorDetail | null): string {
  if (!d) return ''
  const upstream = String(d.upstream_model || '').trim()
  if (upstream) return upstream
  const requested = String(d.requested_model || '').trim()
  if (requested) return requested
  return String(d.model || '').trim()
}

const correlatedUpstream = ref<OpsErrorDetail[]>([])
const correlatedUpstreamLoading = ref(false)

const correlatedUpstreamErrors = computed<OpsErrorDetail[]>(() => correlatedUpstream.value)

const expandedUpstreamDetailIds = ref(new Set<number>())

function getUpstreamResponsePreview(ev: OpsErrorDetail): string {
  const upstreamPayload = resolveUpstreamPayload(ev)
  if (upstreamPayload) return upstreamPayload
  return String(ev.error_body || '').trim()
}

function toggleUpstreamDetail(id: number) {
  const next = new Set(expandedUpstreamDetailIds.value)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  expandedUpstreamDetailIds.value = next
}

async function fetchCorrelatedUpstreamErrors(requestErrorId: number, isCurrent: () => boolean) {
  correlatedUpstreamLoading.value = true
  try {
    const res = await opsAPI.listRequestErrorUpstreamErrors(
      requestErrorId,
      { page: 1, page_size: 100, view: 'all' },
      { include_detail: true }
    )
    if (isCurrent()) correlatedUpstream.value = res.items || []
  } catch (err) {
    if (!isCurrent()) return
    console.error('[OpsErrorDetailModal] Failed to load correlated upstream errors', err)
    correlatedUpstream.value = []
  } finally {
    if (isCurrent()) correlatedUpstreamLoading.value = false
  }
}

function close() {
  emit('update:show', false)
}

function goBack() {
  emit('update:show', false)
  emit('back')
}

function prettyJSON(raw?: string): string {
  if (!raw) return 'N/A'
  try {
    return JSON.stringify(JSON.parse(raw), null, 2)
  } catch {
    return raw
  }
}

async function fetchDetail(id: number, isCurrent: () => boolean) {
  loading.value = true
  try {
    const d = props.errorType === 'upstream'
      ? await opsAPI.getUpstreamErrorDetail(id)
      : await opsAPI.getRequestErrorDetail(id)
    if (isCurrent()) detail.value = d
  } catch (err: any) {
    if (!isCurrent()) return
    detail.value = null
    appStore.showError(err?.message || t('admin.ops.failedToLoadErrorDetail'))
  } finally {
    if (isCurrent()) loading.value = false
  }
}

watch(
  () => [props.show, props.errorId, props.errorType] as const,
  ([show, id, kind], _previous, onCleanup) => {
    detail.value = null
    loading.value = false
    correlatedUpstream.value = []
    correlatedUpstreamLoading.value = false
    expandedUpstreamDetailIds.value = new Set()
    if (!show || typeof id !== 'number' || !(id > 0)) return

    // The same incident can be reopened while either earlier request is still pending.
    let active = true
    onCleanup(() => { active = false })
    const isCurrent = () => active
    void fetchDetail(id, isCurrent)
    if (kind === 'request') void fetchCorrelatedUpstreamErrors(id, isCurrent)
  },
  { immediate: true }
)

function statusBadgeClass(code: number): string {
  if (code >= 500) return 'bg-red-50 text-red-700 ring-red-600/20 dark:bg-red-900/30 dark:text-red-400 dark:ring-red-500/30'
  if (code === 429) return 'bg-purple-50 text-purple-700 ring-purple-600/20 dark:bg-purple-900/30 dark:text-purple-400 dark:ring-purple-500/30'
  if (code >= 400) return 'bg-amber-50 text-amber-700 ring-amber-600/20 dark:bg-amber-900/30 dark:text-amber-400 dark:ring-amber-500/30'
  return 'bg-gray-50 text-gray-700 ring-gray-600/20 dark:bg-gray-900/30 dark:text-gray-400 dark:ring-gray-500/30'
}

const statusClass = computed(() => statusBadgeClass(detail.value ? finalRequestStatusCode(detail.value) : 0))

const upstreamStatusClass = computed(() => statusBadgeClass(detail.value?.upstream_status_code ?? 0))

</script>
