<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { OpsWSPoolHistogram, OpsWSPoolSnapshot } from '@/api/admin/ops'

const props = defineProps<{ pool?: OpsWSPoolSnapshot }>()
const { t, locale } = useI18n()
const percent = computed(() => new Intl.NumberFormat(locale.value, { style: 'percent', maximumFractionDigits: 2 }))
const percentiles = [50, 95, 99]
const latencyKeys = [
  'foreground_dial_success', 'foreground_dial_failure',
  'background_dial_success', 'background_dial_failure', 'foreground_queue',
] as const

function validCount(n: number): boolean {
  return Number.isSafeInteger(n) && n >= 0
}

const rates = computed(() => {
  const fill = props.pool?.fill
  const fg = props.pool?.foreground
  const validFill = fill && [fill.admitted, fill.used, fill.unused_closed, fill.pending].every(validCount)
    && fill.admitted === fill.used + fill.unused_closed + fill.pending
  const validForeground = fg && [fg.delivered, fg.reused, fg.failed, fg.canceled].every(validCount)
    && fg.reused <= fg.delivered
  const decided = validFill ? fill.used + fill.unused_closed : undefined
  return [
    { key: 'utilization', value: fill?.used, total: decided },
    { key: 'unused', value: fill?.unused_closed, total: decided },
    { key: 'reuse', value: fg?.reused, total: validForeground ? fg.delivered : undefined },
  ]
})

const counts = computed(() => ({
  admitted: props.pool?.fill?.admitted,
  pending: props.pool?.fill?.pending,
  failed: props.pool?.foreground?.failed,
  canceled: props.pool?.foreground?.canceled,
}))

function summarize(h?: OpsWSPoolHistogram) {
  if (!h || !validCount(h.count)) return null
  const { count, bounds_ms: bounds, buckets } = h
  if (!Array.isArray(bounds) || !Array.isArray(buckets) || bounds[0] !== 0 ||
    !bounds.every((n, i) => validCount(n) && (i === 0 || n > bounds[i - 1])) ||
    buckets.length !== bounds.length + 1 || !buckets.every(validCount) ||
    buckets.reduce((sum, n) => sum + n, 0) !== count) return null

  // Nearest ranks are bucket upper bounds. The final bucket has no upper bound.
  const values = count === 0 ? [] : percentiles.map((p) => {
    const rank = Math.floor(count / 100) * p + Math.ceil((count % 100) * p / 100)
    let cumulative = 0
    const i = buckets.findIndex(n => {
      cumulative += n
      return cumulative >= rank
    })
    if (i === 0) return '0'
    return i === bounds.length ? `>${bounds[i - 1]}` : `≤${bounds[i]}`
  })
  return { count, values }
}

const latency = computed(() => latencyKeys.map(key => ({
  key, sample: summarize(props.pool?.latency_ms?.[key]),
})))
</script>

<template>
  <p v-if="!pool" class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.ops.wsPool.unavailable') }}</p>
  <details v-else class="border-t border-gray-200 pt-2 text-xs text-gray-600 dark:border-white/10 dark:text-gray-300">
    <summary class="cursor-pointer font-medium text-gray-800 dark:text-gray-100">
      {{ t('admin.ops.wsPool.title') }}
    </summary>
    <div class="pool space-y-2 pt-2 tabular-nums">
      <p>{{ t('admin.ops.wsPool.scope') }}</p>
      <dl class="rates grid grid-cols-3 gap-2">
        <div v-for="{ key, value, total } in rates" :key="key" class="rounded-lg bg-gray-50 p-2 dark:bg-white/5">
          <dt>{{ t(`admin.ops.wsPool.${key}`) }}</dt>
          <dd class="my-0.5 text-sm font-semibold text-gray-900 dark:text-white">
            {{ total && value !== undefined ? percent.format(value / total) : t('admin.ops.noData') }}
          </dd>
          <dd v-if="total !== undefined && value !== undefined">{{ value.toLocaleString() }} / {{ total.toLocaleString() }}</dd>
        </div>
      </dl>
      <dl class="grid grid-cols-[repeat(auto-fit,minmax(min(100%,10rem),1fr))] gap-x-4 gap-y-1">
        <div v-for="(count, key) in counts" :key="key" class="flex justify-between gap-1">
          <dt>{{ t(`admin.ops.wsPool.${key}`) }}</dt>
          <dd>{{ count !== undefined && validCount(count) ? count.toLocaleString() : t('admin.ops.noData') }}</dd>
        </div>
      </dl>
      <p class="text-gray-500 dark:text-gray-400">{{ t('admin.ops.wsPool.ratesHint') }}</p>
      <table class="w-full text-right">
        <caption class="pb-1 text-left font-medium text-gray-800 dark:text-gray-100">{{ t('admin.ops.wsPool.latency') }}</caption>
        <thead>
          <tr>
            <th scope="col" class="text-left">{{ t('admin.ops.wsPool.stage') }}</th>
            <th scope="col">{{ t('admin.ops.wsPool.samples') }}</th>
            <th v-for="p in percentiles" :key="p" scope="col">P{{ p }}</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-gray-100 dark:divide-white/10">
          <tr v-for="{ key, sample } in latency" :key="key">
            <th scope="row" class="text-left font-normal">{{ t(`admin.ops.wsPool.${key}`) }}</th>
            <td v-if="sample">{{ sample.count.toLocaleString() }}</td>
            <template v-if="sample?.values.length">
              <td v-for="(value, i) in sample.values" :key="i">{{ value }}</td>
            </template>
            <td v-else :colspan="sample ? 3 : 4">{{ t('admin.ops.noData') }}</td>
          </tr>
        </tbody>
      </table>
      <p class="text-gray-500 dark:text-gray-400">{{ t('admin.ops.wsPool.latencyHint') }}</p>
    </div>
  </details>
</template>

<style scoped>
.pool {
  container-type: inline-size;
  overflow-wrap: anywhere;
}
th, td {
  padding: 0.25rem 0.125rem;
}
@container (max-width: 25rem) {
  .rates {
    grid-template-columns: 1fr;
  }
  .rates > div {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.5rem;
  }
  .rates dt {
    margin-right: auto;
  }
  table, caption, thead, tbody {
    display: block;
  }
  tr {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
  }
  thead th:first-child {
    display: none;
  }
  tbody th {
    grid-column: 1 / -1;
  }
  td[colspan="3"] {
    grid-column: span 3;
  }
  td[colspan="4"] {
    grid-column: 1 / -1;
  }
}
</style>
