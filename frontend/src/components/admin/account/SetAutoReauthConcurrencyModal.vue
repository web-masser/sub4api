<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.bulkSetAutoReauthConcurrency.title')"
    width="narrow"
    @close="handleClose"
  >
    <div class="space-y-4">
      <p class="text-sm text-gray-600 dark:text-gray-300">
        {{ t('admin.accounts.bulkSetAutoReauthConcurrency.hint') }}
      </p>
      <div>
        <label class="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-300">
          {{ t('admin.accounts.bulkSetAutoReauthConcurrency.label') }}
        </label>
        <input
          v-model.number="concurrency"
          type="number"
          min="1"
          step="1"
          class="w-full rounded-lg border border-gray-300 bg-white px-3 py-2 text-sm text-gray-900 dark:border-dark-600 dark:bg-dark-800 dark:text-gray-100"
          :class="{ 'border-red-500': concurrencyInvalid }"
          :disabled="loading || submitting"
        />
        <p v-if="concurrencyInvalid" class="mt-1 text-xs text-red-500">
          {{ t('admin.accounts.bulkSetAutoReauthConcurrency.invalid') }}
        </p>
      </div>
      <p v-if="loading" class="text-xs text-gray-500 dark:text-gray-400">
        {{ t('admin.accounts.bulkSetAutoReauthConcurrency.loading') }}
      </p>
    </div>

    <template #footer>
      <div class="flex justify-end gap-3">
        <button type="button" class="btn btn-secondary" :disabled="loading || submitting" @click="handleClose">
          {{ t('common.cancel') }}
        </button>
        <button
          type="button"
          class="btn btn-primary"
          :disabled="!formValid || loading || submitting"
          @click="handleConfirm"
        >
          {{ t('common.save') }}
        </button>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { adminAPI } from '@/api/admin'
import BaseDialog from '@/components/common/BaseDialog.vue'

const props = defineProps<{
  show: boolean
}>()

const emit = defineEmits<{
  close: []
}>()

const { t } = useI18n()
const appStore = useAppStore()
const concurrency = ref(5)
const loading = ref(false)
const submitting = ref(false)

const concurrencyInvalid = computed(() => {
  if (loading.value || submitting.value) return false
  return !Number.isInteger(concurrency.value) || concurrency.value < 1
})

const formValid = computed(() => !concurrencyInvalid.value)

const handleClose = () => {
  if (loading.value || submitting.value) return
  emit('close')
}

const loadConfig = async () => {
  loading.value = true
  try {
    const config = await adminAPI.reauthorize.getConfig()
    concurrency.value = config.auto_reauth_concurrency ?? 5
  } catch (error: any) {
    appStore.showError(error?.message || t('admin.accounts.bulkSetAutoReauthConcurrency.failed'))
  } finally {
    loading.value = false
  }
}

const handleConfirm = async () => {
  if (!formValid.value || submitting.value) return
  submitting.value = true
  try {
    await adminAPI.reauthorize.updateConfig({ auto_reauth_concurrency: concurrency.value })
    appStore.showSuccess(t('admin.accounts.bulkSetAutoReauthConcurrency.success', { count: concurrency.value }))
    emit('close')
  } catch (error: any) {
    appStore.showError(error?.message || t('admin.accounts.bulkSetAutoReauthConcurrency.failed'))
  } finally {
    submitting.value = false
  }
}

watch(
  () => props.show,
  (visible) => {
    if (visible) {
      concurrency.value = 5
      void loadConfig()
    }
  }
)
</script>
