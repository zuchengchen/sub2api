<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { OpsWorkerRuntimeStatus } from '@/api/admin/ops'
import OpsCodexTransport from './OpsCodexTransport.vue'
import OpsWSPoolMetrics from './OpsWSPoolMetrics.vue'

const props = defineProps<{
  status: OpsWorkerRuntimeStatus | null
  loading?: boolean
}>()

const { t } = useI18n()
const workers = computed(() => props.status?.workers ?? [])
const runningCount = computed(() => workers.value.filter((w) => w.Lifecycle?.State === 'running').length)
const wsCounters = ['dial', 'reused', 'forbidden', 'backoff', 'probe', 'bridge_attempt',
  'bridge_success', 'bridge_failure', 'terminal_edge', 'output_turns', 'first_output_ms'] as const
</script>

<template>
  <div :aria-busy="loading" class="min-w-0 rounded-2xl border border-gray-200/70 bg-[var(--glass-bg-content)] p-4 shadow-sm dark:border-white/10">
    <div class="mb-3 flex items-center justify-between">
      <h3 class="text-sm font-bold text-gray-900 dark:text-white">{{ t('admin.ops.workerRuntime.title') }}</h3>
      <span class="text-[10px] text-gray-500">{{ t('admin.ops.workerRuntime.scope') }}</span>
    </div>
    <div v-if="loading && !status" class="h-8 animate-pulse rounded bg-gray-200 dark:bg-gray-700" />
    <div v-else-if="!status" class="text-xs text-gray-500">{{ t('admin.ops.workerRuntime.unavailable') }}</div>
    <div v-else class="space-y-2">
      <div class="text-xs text-gray-600 dark:text-gray-300">
        {{ t('admin.ops.workerRuntime.workers') }}: {{ runningCount }}/{{ workers.length }}
      </div>
      <div v-for="worker in workers" :key="worker.Descriptor.Name" class="flex items-center justify-between text-xs">
        <span class="font-mono text-gray-800 dark:text-gray-100">{{ worker.Descriptor.Name }}</span>
        <span>{{ worker.Lifecycle.State === 'running' ? t('admin.ops.workerRuntime.running') : t('admin.ops.workerRuntime.stopped') }}</span>
      </div>
      <details v-if="status.openai_ws" class="border-t border-gray-200 pt-2 text-xs dark:border-white/10">
        <summary class="cursor-pointer font-medium text-gray-800 dark:text-gray-100">
          {{ t('admin.ops.wsRecovery.title') }}
        </summary>
        <p class="my-2 text-gray-500 dark:text-gray-400">{{ t('admin.ops.wsRecovery.scope') }}</p>
        <dl class="grid grid-cols-1 gap-x-4 gap-y-1 sm:grid-cols-2">
          <div v-for="key in wsCounters" :key="key" class="flex items-baseline justify-between gap-2">
            <dt class="text-gray-600 dark:text-gray-300">{{ t(`admin.ops.wsRecovery.${key}`) }}</dt>
            <dd class="font-mono tabular-nums text-gray-900 dark:text-white">{{ status.openai_ws[key]?.toLocaleString() ?? '—' }}</dd>
          </div>
        </dl>
      </details>
      <OpsWSPoolMetrics :pool="status.openai_ws_transport?.pool" />
      <OpsCodexTransport v-if="status.codex_transport" :status="status.codex_transport" />
    </div>
  </div>
</template>
