<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { OpsCodexConfirmed, OpsCodexTransportMetrics, OpsCodexTransportStatus } from '@/api/admin/ops'

const props = defineProps<{
  status: OpsCodexTransportStatus
  summaryOnly?: boolean
}>()

const { t, locale } = useI18n()
const noData = computed(() => t('admin.ops.noData'))
const label = (key: string) => t('admin.ops.codexTransport.' + key)
const valid = (n?: number): n is number => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0
const count = (n?: number) => valid(n) ? n.toLocaleString(locale.value) : noData.value

const modes = ['off', 'selected', 'all', 'invalid']
const protocolMismatch = computed(() => {
  const s = props.status
  return s.healthy && !!s.target_version && !!s.protocol_version && s.protocol_version !== s.target_version
})
const summary = computed(() => {
  const s = props.status
  const mode = s.mode === 'selected'
    ? t('admin.ops.codexTransport.selected', { count: count(s.selected_accounts) })
    : modes.includes(s.mode) ? label(s.mode) : noData.value

  // Successful IPC health checks confirm the pinned client and protocol together.
  const confirmed = s.healthy && s.target_version && s.protocol_version === s.target_version
  const active = s.mode === 'selected' || s.mode === 'all'
  return {
    rollout: mode,
    service: s.healthy
      ? label(protocolMismatch.value ? 'mismatch' : 'healthy')
      : label(s.mode === 'off' ? 'unconfirmed' : 'unavailable'),
    target: s.target_version || noData.value,
    effective: confirmed && active ? s.target_version : noData.value,
    protocol: s.healthy && s.protocol_version || noData.value,
    build: s.healthy && s.build || noData.value,
    fallback: label(s.degraded ? 'degraded' : 'normal'),
  }
})

function averageMs(metrics?: OpsCodexTransportMetrics) {
  if (!valid(metrics?.rust_attempts) || !metrics.rust_attempts || !valid(metrics.header_time_us)) {
    return noData.value
  }
  return (metrics.header_time_us / metrics.rust_attempts / 1000).toLocaleString(locale.value, {
    maximumFractionDigits: 3,
  })
}

const metrics = ['rust_attempts', 'go_attempts', 'rust_responses', 'transport_errors'] as const
const confirmedRoutes = [
  'http_unary', 'http_sse', 'http_via_ws', 'ws_ctx_pool', 'ws_passthrough',
] as const satisfies readonly (keyof OpsCodexConfirmed)[]
const counters = [
  'in_flight', 'active_http', 'active_ws', 'queued', 'resident_bytes', 'fd_count',
  'stream_errors', 'socket_unavailable', 'recovery_holds', 'connect_failures', 'blocked_replays',
  'fallbacks', 'recoveries', 'degraded_ms',
] as const
</script>

<template>
  <section class="min-w-0 space-y-2 border-t border-gray-200 pt-2 text-xs text-gray-800 [overflow-wrap:anywhere] dark:border-white/10 dark:text-gray-100">
    <h4 class="font-semibold">{{ label('title') }}</h4>
    <dl class="grid grid-cols-1 gap-x-4 gap-y-1 sm:grid-cols-2">
      <div v-for="(value, key) in summary" :key="key" class="flex justify-between gap-2">
        <dt class="text-gray-600 dark:text-gray-300">{{ label(key) }}</dt>
        <dd
          class="text-right font-medium"
          :class="{ 'text-amber-700 dark:text-amber-400': (key === 'fallback' && status.degraded)
            || (key === 'rollout' && status.mode === 'invalid')
            || (key === 'service' && (protocolMismatch || (!status.healthy && status.mode !== 'off'))) }"
        >{{ value }}</dd>
      </div>
    </dl>
    <details v-if="!summaryOnly">
      <summary class="cursor-pointer font-medium">{{ label('metrics') }}</summary>
      <p class="my-2 text-gray-500 dark:text-gray-400">{{ label('scope') }}</p>
      <table class="w-full table-fixed text-right tabular-nums">
        <thead>
          <tr>
            <th scope="col" class="w-1/2 text-left">{{ label('metric') }}</th>
            <th scope="col">HTTP</th>
            <th scope="col">{{ label('ws') }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="key in metrics" :key="key">
            <th scope="row" class="text-left font-normal">{{ label(key) }}</th>
            <td>{{ count(status.http?.[key]) }}</td>
            <td>{{ count(status.ws?.[key]) }}</td>
          </tr>
          <tr>
            <th scope="row" class="text-left font-normal">{{ label('meanMs') }}</th>
            <td>{{ averageMs(status.http) }}</td>
            <td>{{ averageMs(status.ws) }}</td>
          </tr>
        </tbody>
      </table>
      <dl class="mt-2 grid grid-cols-1 gap-x-4 gap-y-1 tabular-nums sm:grid-cols-2">
        <div v-for="key in (['rust_writes', 'go_writes'] as const)" :key="key" class="flex justify-between gap-2">
          <dt class="text-gray-600 dark:text-gray-300">{{ label(key) }}</dt>
          <dd>{{ count(status.ws?.[key]) }}</dd>
        </div>
        <div v-for="key in counters" :key="key" class="flex justify-between gap-2">
          <dt class="text-gray-600 dark:text-gray-300">{{ label(key) }}</dt>
          <dd>{{ count(status[key]) }}</dd>
        </div>
      </dl>
    </details>
    <details v-if="!summaryOnly && status.confirmed" class="border-t border-gray-200 pt-2 dark:border-white/10">
      <summary class="cursor-pointer font-medium">{{ label('confirmedTitle') }}</summary>
      <p class="my-2 text-gray-600 dark:text-gray-300">{{ label('confirmedScope') }}</p>
      <dl class="grid grid-cols-1 gap-x-4 gap-y-1 tabular-nums sm:grid-cols-2">
        <div v-for="key in confirmedRoutes" :key="key" class="flex items-baseline justify-between gap-2">
          <dt class="text-gray-600 dark:text-gray-300">{{ label(key) }}</dt>
          <dd class="text-right font-medium">{{ count(status.confirmed?.[key]) }}</dd>
        </div>
      </dl>
      <p class="mt-2 text-gray-600 dark:text-gray-300">{{ label('confirmedExclusions') }}</p>
      <p class="mt-1 text-gray-600 dark:text-gray-300">{{ label('confirmedLimits') }}</p>
    </details>
  </section>
</template>
