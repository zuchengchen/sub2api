<template>
  <BaseDialog
    :show="true"
    :title="t('admin.groups.deleteGroup')"
    :show-close-button="!submitting"
    @close="close"
  >
    <div class="space-y-4 text-sm text-gray-700 dark:text-gray-200">
      <p v-if="error" role="alert" class="text-red-600 dark:text-red-400">{{ error }}</p>
      <p v-if="loading" role="status">{{ t('common.loading') }}</p>
      <template v-else-if="impact">
        <p class="break-words font-semibold">{{ impact.group_name }} (#{{ impact.group_id }})</p>
        <dl class="grid grid-cols-3 gap-2 rounded-lg bg-gray-50 p-3 text-center dark:bg-dark-800">
          <div v-for="item in counts" :key="item.label">
            <dt class="text-xs">{{ item.label }}</dt>
            <dd class="mt-1 text-lg font-semibold tabular-nums">{{ item.value }}</dd>
          </div>
        </dl>
        <p>{{ t('admin.groups.deleteReview.consequences') }}</p>
        <label v-if="hasMembers" class="flex items-start gap-2">
          <input v-model="acknowledged" class="checkbox mt-0.5" type="checkbox" :disabled="submitting" />
          {{ t('admin.groups.deleteReview.confirm', { name: impact.group_name, id: impact.group_id }) }}
        </label>
      </template>
    </div>
    <template #footer>
      <button type="button" class="btn btn-secondary" :disabled="submitting" @click="close">
        {{ t('common.cancel') }}
      </button>
      <button v-if="!impact && !loading" type="button" class="btn btn-primary" @click="load()">
        {{ t('common.tryAgain') }}
      </button>
      <button v-else type="button" class="btn btn-danger" :disabled="!canDelete" @click="submit">
        {{ t(submitting ? 'common.submitting' : 'common.delete') }}
      </button>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { adminAPI } from '@/api/admin'
import type { GroupDeleteImpact } from '@/api/admin/groups'
import BaseDialog from '@/components/common/BaseDialog.vue'

const props = defineProps<{ groupId: number }>()
const emit = defineEmits<{ close: []; deleted: [] }>()
const { t } = useI18n()
const impact = ref<GroupDeleteImpact | null>(null)
const acknowledged = ref(false)
const loading = ref(true)
const submitting = ref(false)
const error = ref('')
const counts = computed(() => [
  { label: t('admin.groups.deleteReview.users'), value: impact.value?.user_count },
  { label: t('admin.groups.deleteReview.keys'), value: impact.value?.key_count },
  { label: t('admin.groups.deleteReview.subscriptions'), value: impact.value?.active_subscription_count }
])
const hasMembers = computed(() => !!(impact.value?.key_count || impact.value?.active_subscription_count))
const canDelete = computed(() => impact.value?.group_id === props.groupId && !submitting.value &&
  !loading.value && (!hasMembers.value || acknowledged.value))

function close() {
  if (!submitting.value) emit('close')
}

async function load(message = '') {
  loading.value = true
  error.value = message
  impact.value = null
  acknowledged.value = false
  try {
    const data = await adminAPI.groups.getDeleteImpact(props.groupId)
    const totals = [data.key_count, data.user_count, data.active_subscription_count]
    if (data.group_id !== props.groupId || !data.impact_token || !data.group_name ||
      !totals.every((n) => Number.isSafeInteger(n) && n >= 0)) {
      throw new Error('Invalid group deletion preview')
    }
    impact.value = data
  } catch {
    error.value = t('admin.groups.deleteReview.unavailable')
  } finally {
    loading.value = false
  }
}

async function submit() {
  if (!impact.value || !canDelete.value) return
  submitting.value = true
  try {
    await adminAPI.groups.delete(props.groupId, impact.value)
    emit('deleted')
  } catch (err) {
    const reason = (err as { reason?: string })?.reason
    const message = reason === 'GROUP_DELETE_IMPACT_CHANGED' ? 'admin.groups.deleteReview.changed'
      : reason === 'GROUP_NOT_EMPTY' ? 'admin.groups.deleteReview.notEmpty' : 'admin.groups.failedToDelete'
    await load(t(message))
  } finally {
    submitting.value = false
  }
}

onMounted(() => load())
</script>
