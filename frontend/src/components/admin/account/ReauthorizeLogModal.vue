<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.reauthorize.authLogTitle')"
    width="normal"
    @close="handleClose"
  >
    <div class="space-y-3">
      <!-- Job meta -->
      <div
        v-if="state"
        class="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-xl border border-gray-200 bg-gray-50 px-3 py-2 text-sm dark:border-dark-500 dark:bg-dark-700"
      >
        <span class="font-medium text-gray-900 dark:text-gray-100">{{ account?.name }}</span>
        <span class="rounded bg-gray-200 px-1.5 py-0.5 text-[10px] font-medium uppercase dark:bg-dark-500">
          {{ state.method }}
        </span>
        <span :class="statusClass">{{ statusLabel }}</span>
        <span v-if="state.started_at" class="text-xs text-gray-500 dark:text-gray-400">
          {{ t('admin.accounts.reauthorize.startedAt') }}: {{ state.started_at }}
        </span>
        <span v-if="state.finished_at" class="text-xs text-gray-500 dark:text-gray-400">
          {{ t('admin.accounts.reauthorize.finishedAt') }}: {{ state.finished_at }}
        </span>
        <span v-if="state.error" class="w-full text-xs text-red-500">{{ state.error }}</span>
      </div>

      <!-- Log terminal -->
      <div class="relative">
        <div
          ref="terminalRef"
          class="max-h-[330px] min-h-[180px] overflow-y-auto rounded-xl border border-gray-700 bg-gray-900 p-4 font-mono text-sm dark:border-dark-800 dark:bg-black"
        >
          <div v-if="state === null" class="text-gray-500">{{ t('admin.accounts.reauthorize.logEmpty') }}</div>
          <div v-else-if="state.log.length === 0" class="text-gray-500">
            {{ t('admin.accounts.reauthorize.logEmpty') }}
          </div>
          <div v-for="(line, index) in state?.log" :key="index" :class="levelClass(line.level)">
            <span class="mr-1 text-gray-600">{{ line.time }}</span>{{ line.message }}
          </div>
        </div>
        <button
          v-if="state !== null"
          class="absolute bottom-2 right-2 rounded-md bg-dark-600/80 px-2 py-1 text-xs text-gray-300 hover:bg-dark-500"
          @click="refresh"
        >
          {{ t('admin.accounts.reauthorize.logRefresh') }}
        </button>
      </div>
    </div>

    <template #footer>
      <div class="flex justify-end">
        <button
          class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500"
          @click="handleClose"
        >
          {{ t('common.close') }}
        </button>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { adminAPI } from '@/api/admin'
import type { AuthJobState } from '@/api/admin/reauthorize'
import type { Account } from '@/types'

const { t } = useI18n()

const props = defineProps<{
  show: boolean
  account: Account | null
}>()

const emit = defineEmits<{
  (e: 'close'): void
}>()

const state = ref<AuthJobState | null>(null)

const statusClass = computed(() => {
  switch (state.value?.status) {
    case 'success':
      return 'rounded-full bg-green-100 px-2 py-0.5 text-xs font-semibold text-green-700 dark:bg-green-500/20 dark:text-green-400'
    case 'failed':
      return 'rounded-full bg-red-100 px-2 py-0.5 text-xs font-semibold text-red-700 dark:bg-red-500/20 dark:text-red-400'
    case 'running':
      return 'rounded-full bg-blue-100 px-2 py-0.5 text-xs font-semibold text-blue-700 dark:bg-blue-500/20 dark:text-blue-400'
    default:
      return 'rounded-full bg-gray-100 px-2 py-0.5 text-xs font-semibold text-gray-600 dark:bg-gray-700 dark:text-gray-400'
  }
})

const statusLabel = computed(() => {
  switch (state.value?.status) {
    case 'success':
      return t('admin.accounts.reauthorize.logStatusSuccess')
    case 'failed':
      return t('admin.accounts.reauthorize.logStatusFailed')
    case 'running':
      return t('admin.accounts.reauthorize.logStatusRunning')
    default:
      return t('admin.accounts.reauthorize.logStatusNone')
  }
})

const levelClass = (level: string) => {
  const map: Record<string, string> = {
    info: 'text-cyan-300',
    debug: 'text-gray-500',
    warn: 'text-yellow-300',
    error: 'text-red-400',
    success: 'text-green-400'
  }
  return map[level] || 'text-gray-300'
}

const refresh = async () => {
  if (!props.account) return
  try {
    state.value = await adminAPI.reauthorize.getAuthLog(props.account.id)
  } catch (e) {
    state.value = null
  }
}

const handleClose = () => emit('close')

watch(
  () => props.show,
  async (newVal) => {
    if (newVal && props.account) {
      state.value = null
      await refresh()
    }
  }
)
</script>