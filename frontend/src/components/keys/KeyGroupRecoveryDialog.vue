<template>
  <BaseDialog :show="true" :title="t('keys.recovery.open')" :show-close-button="!saving" @close="close">
    <div class="space-y-4 text-sm text-gray-700 dark:text-gray-200">
      <p class="break-words font-semibold">{{ keyName }} (#{{ keyId }})</p>
      <p class="text-amber-700 dark:text-amber-300">{{ reason }} · {{ t('keys.recovery.source', { id: fromGroupId }) }}</p>
      <p>{{ t('keys.recovery.preserve') }}</p>
      <p v-if="error" role="alert" class="text-red-600 dark:text-red-400">{{ error }}</p>
      <p v-if="loading" role="status">{{ t('common.loading') }}</p>
      <p v-else-if="!groups.length && !error" role="status">{{ t('keys.recovery.noEligible') }}</p>
      <label v-if="groups.length" class="block">
        {{ t('keys.recovery.destination') }}
        <select v-model="targetId" class="input mt-1" :disabled="saving" @change="loadPreview">
          <option :value="null" disabled>{{ t('keys.selectGroup') }}</option>
          <option v-for="group in groups" :key="group.id" :value="group.id">
            {{ group.name }} (#{{ group.id }}) · {{ group.platform }}
          </option>
        </select>
      </label>
      <p v-if="previewing" role="status">{{ t('common.loading') }}</p>
      <div v-if="preview" class="space-y-3 rounded-lg bg-gray-50 p-3 dark:bg-dark-800">
        <GroupOptionItem
          :name="preview.group.name"
          :platform="preview.group.platform"
          :subscription-type="preview.group.subscription_type"
          :description="preview.group.description"
          :rate-multiplier="preview.group.rate_multiplier"
          :user-rate-multiplier="preview.user_rate_multiplier"
          :peak-rate-enabled="preview.group.peak_rate_enabled"
          :peak-start="preview.group.peak_start"
          :peak-end="preview.group.peak_end"
          :peak-rate-multiplier="preview.group.peak_rate_multiplier"
          :show-checkmark="false"
        />
        <p v-if="preview.group.allow_image_generation && preview.group.image_rate_independent">
          {{ t('keys.recovery.imageRate', { rate: preview.group.image_rate_multiplier }) }}
        </p>
        <p v-if="preview.group.video_rate_independent">
          {{ t('keys.recovery.videoRate', { rate: preview.group.video_rate_multiplier }) }}
        </p>
        <p>{{ t('keys.recovery.models') }}</p>
        <ul v-if="preview.models.length" class="max-h-40 space-y-1 overflow-y-auto text-xs">
          <li v-for="model in preview.models" :key="model" class="flex justify-between gap-3">
            <span class="break-all">{{ model }}</span>
            <span class="shrink-0 tabular-nums">
              {{ preview.model_rate_overrides[model] ?? preview.user_rate_multiplier ?? preview.group.rate_multiplier }}×
            </span>
          </li>
        </ul>
        <p v-else class="text-xs">{{ t('keys.recovery.noModels') }}</p>
      </div>
    </div>
    <template #footer>
      <button type="button" class="btn btn-secondary" :disabled="saving" @click="close">
        {{ t('common.cancel') }}
      </button>
      <button v-if="error && !loading" type="button" class="btn btn-secondary" :disabled="saving" @click="load()">
        {{ t('common.tryAgain') }}
      </button>
      <button type="button" class="btn btn-primary" :disabled="!canSubmit" @click="submit">
        {{ t(saving ? 'common.submitting' : 'keys.recovery.confirm') }}
      </button>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { keysAPI, userGroupsAPI } from '@/api'
import type { KeyRebindOption } from '@/api/keys'
import type { Group } from '@/types'
import BaseDialog from '@/components/common/BaseDialog.vue'
import GroupOptionItem from '@/components/common/GroupOptionItem.vue'

const props = defineProps<{ keyId: number; keyName: string; fromGroupId: number; reason: string }>()
const emit = defineEmits<{ close: []; updated: [] }>()
const { t } = useI18n()
const groups = ref<Group[]>([])
const targetId = ref<number | null>(null)
const preview = ref<KeyRebindOption | null>(null)
const loading = ref(true)
const previewing = ref(false)
const saving = ref(false)
const error = ref('')
let requestId = 0
const canSubmit = computed(() => !loading.value && !previewing.value && !saving.value &&
  preview.value?.group.id === targetId.value && preview.value?.from_group_id === props.fromGroupId)

function close() {
  if (!saving.value) emit('close')
}

async function load(message = '') {
  requestId++
  loading.value = true
  groups.value = []
  preview.value = null
  previewing.value = false
  targetId.value = null
  error.value = message
  try {
    const available = await userGroupsAPI.getAvailable()
    groups.value = available.filter((group) => group.id !== props.fromGroupId && group.status === 'active')
  } catch {
    error.value = t('keys.recovery.unavailable')
  } finally {
    loading.value = false
  }
}

async function loadPreview() {
  const current = ++requestId
  const id = targetId.value
  preview.value = null
  error.value = ''
  if (!id) return
  previewing.value = true
  try {
    const data = await keysAPI.getRebindOption(props.keyId, id)
    if (current !== requestId) return
    if (data.from_group_id !== props.fromGroupId || data.group.id !== id || data.group.status !== 'active') {
      error.value = t('keys.recovery.changed')
      return
    }
    preview.value = data
  } catch {
    if (current === requestId) error.value = t('keys.recovery.unavailable')
  } finally {
    if (current === requestId) previewing.value = false
  }
}

async function submit() {
  if (!canSubmit.value || !targetId.value) return
  saving.value = true
  try {
    await keysAPI.update(props.keyId, {
      confirm_rebind: true,
      from_group_id: props.fromGroupId,
      group_id: targetId.value
    })
    emit('updated')
  } catch {
    await load(t('keys.recovery.changed'))
  } finally {
    saving.value = false
  }
}

onMounted(() => load())
</script>
