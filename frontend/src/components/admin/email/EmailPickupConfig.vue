<template>
  <div class="space-y-4">
    <!-- Header -->
    <div class="flex items-center justify-between">
      <div>
        <h2 class="text-sm font-semibold text-gray-900 dark:text-gray-100">
          {{ t('admin.emails.pickupConfigTitle') }}
        </h2>
        <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
          {{ t('admin.emails.pickupConfigDesc') }}
        </p>
      </div>
      <div class="flex gap-2">
        <button class="btn btn-secondary" :disabled="saving" @click="loadConfig">
          <Icon name="refresh" size="md" :class="saving ? 'animate-spin' : ''" />
          <span class="ml-1.5">{{ t('common.refresh') }}</span>
        </button>
        <button class="btn btn-secondary" :disabled="saving" @click="resetToDefaults">
          {{ t('admin.emails.pickupResetDefaults') }}
        </button>
        <button class="btn btn-primary" :disabled="saving || !dirty" @click="saveConfig">
          <Icon name="check" size="md" />
          <span class="ml-1.5">{{ saving ? t('common.loading') : t('common.save') }}</span>
        </button>
      </div>
    </div>

    <!-- Error -->
    <div v-if="errorMessage" class="rounded-lg bg-red-50 p-3 text-sm text-red-600 dark:bg-red-500/10 dark:text-red-400">
      {{ errorMessage }}
    </div>

    <!-- Summary cards -->
    <div class="flex flex-wrap gap-3">
      <div class="rounded-lg border border-gray-200 bg-gray-50 px-4 py-2 dark:border-dark-600 dark:bg-dark-800">
        <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.emails.pickupRoundDuration') }}:</span>
        <span class="ml-1 font-semibold text-gray-900 dark:text-gray-100">{{ roundDuration }}s</span>
      </div>
      <div class="rounded-lg border border-gray-200 bg-gray-50 px-4 py-2 dark:border-dark-600 dark:bg-dark-800">
        <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.emails.pickupRepeatRounds') }}:</span>
        <span class="ml-1 font-semibold text-gray-900 dark:text-gray-100">{{ localRepeat }}</span>
      </div>
      <div class="rounded-lg border border-primary-200 bg-primary-50 px-4 py-2 dark:border-primary-500/30 dark:bg-primary-500/10">
        <span class="text-xs text-primary-600 dark:text-primary-400">{{ t('admin.emails.pickupTotalDuration') }}:</span>
        <span class="ml-1 font-bold text-primary-700 dark:text-primary-300">{{ totalDuration }}s</span>
      </div>
    </div>

    <!-- Repeat rounds -->
    <div class="flex items-center gap-3">
      <label class="text-sm font-medium text-gray-700 dark:text-gray-300">
        {{ t('admin.emails.pickupRepeatRoundsLabel') }}
      </label>
      <input
        v-model.number="localRepeat"
        type="number"
        min="0"
        max="10"
        class="input w-20 text-center"
      />
      <span class="text-xs text-gray-500 dark:text-gray-400">
        {{ t('admin.emails.pickupRepeatHint') }}
      </span>
    </div>

    <!-- Chain table -->
    <div v-if="loading" class="py-8 text-center text-sm text-gray-500 dark:text-gray-400">
      {{ t('common.loading') }}...
    </div>
    <div v-else class="overflow-hidden rounded-xl border border-gray-200 dark:border-dark-600">
      <table class="w-full text-sm">
        <thead>
          <tr class="border-b border-gray-200 bg-gray-50 text-left text-xs uppercase tracking-wide text-gray-500 dark:border-dark-600 dark:bg-dark-800 dark:text-gray-400">
            <th class="w-12 px-4 py-2">#</th>
            <th class="px-4 py-2">{{ t('admin.emails.pickupMethodName') }}</th>
            <th class="px-4 py-2">{{ t('admin.emails.pickupMethodDesc') }}</th>
            <th class="w-28 px-4 py-2">{{ t('admin.emails.pickupDuration') }}</th>
            <th class="w-20 px-4 py-2">{{ t('admin.emails.pickupEnabled') }}</th>
            <th class="w-24 px-4 py-2 text-right">{{ t('common.actions') }}</th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="(step, index) in localSteps"
            :key="step.method"
            class="border-b border-gray-100 last:border-0 dark:border-dark-700"
            :class="{ 'bg-gray-50/50 opacity-60 dark:bg-dark-800/50': !step.enabled }"
          >
            <td class="px-4 py-3 text-gray-500 dark:text-gray-400">{{ index + 1 }}</td>
            <td class="px-4 py-3 font-medium text-gray-900 dark:text-gray-100">
              {{ getMethodLabel(step.method) }}
            </td>
            <td class="px-4 py-3 text-xs text-gray-500 dark:text-gray-400">
              {{ getMethodDetail(step.method) }}
            </td>
            <td class="px-4 py-3">
              <input
                v-model.number="step.duration_sec"
                type="number"
                min="5"
                max="300"
                :disabled="!step.enabled"
                class="input w-20 text-center"
              />
            </td>
            <td class="px-4 py-3">
              <button
                type="button"
                :class="[
                  'relative inline-flex h-6 w-11 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors',
                  step.enabled ? 'bg-primary-500' : 'bg-gray-300 dark:bg-dark-500'
                ]"
                @click="step.enabled = !step.enabled"
              >
                <span
                  :class="[
                    'pointer-events-none inline-block h-5 w-5 rounded-full bg-white shadow ring-0 transition-transform',
                    step.enabled ? 'translate-x-5' : 'translate-x-0'
                  ]"
                />
              </button>
            </td>
            <td class="px-4 py-3 text-right">
              <div class="flex items-center justify-end gap-1">
                <button
                  type="button"
                  class="btn btn-secondary btn-sm"
                  :disabled="index === 0"
                  :title="t('admin.emails.pickupMoveUp')"
                  @click="moveStep(index, -1)"
                >
                  <Icon name="chevronUp" size="sm" />
                </button>
                <button
                  type="button"
                  class="btn btn-secondary btn-sm"
                  :disabled="index === localSteps.length - 1"
                  :title="t('admin.emails.pickupMoveDown')"
                  @click="moveStep(index, 1)"
                >
                  <Icon name="chevronDown" size="sm" />
                </button>
              </div>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- Flow visualization -->
    <div v-if="enabledSteps.length > 0" class="rounded-lg border border-gray-200 bg-gray-50 p-4 dark:border-dark-600 dark:bg-dark-800">
      <div class="text-xs font-semibold uppercase tracking-wide text-gray-500 dark:text-gray-400">
        {{ t('admin.emails.pickupFlow') }}
      </div>
      <div class="mt-2 flex flex-wrap items-center gap-2">
        <template v-for="(step, i) in enabledSteps" :key="step.method">
          <span class="rounded-lg bg-primary-100 px-3 py-1.5 text-sm font-medium text-primary-700 dark:bg-primary-500/20 dark:text-primary-300">
            {{ getMethodLabel(step.method) }}
            <span class="ml-1 text-xs opacity-70">({{ step.duration_sec }}s)</span>
          </span>
          <Icon v-if="i < enabledSteps.length - 1" name="arrowRight" size="sm" class="text-gray-400" />
        </template>
        <Icon name="sync" size="sm" class="ml-1 text-gray-400" />
      </div>
      <div class="mt-2 text-xs text-gray-500 dark:text-gray-400">
        {{ t('admin.emails.pickupFlowSummary', { round: roundDuration, total: totalDuration }) }}
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { Icon } from '@/components/icons'
import { adminAPI } from '@/api/admin'
import type { PickupChainStep } from '@/api/admin/reauthorize'

const { t } = useI18n()

interface LocalStep {
  method: string
  duration_sec: number
  enabled: boolean
}

const DEFAULT_STEPS: LocalStep[] = [
  { method: 'microsoft_nerver', duration_sec: 20, enabled: true },
  { method: 'microsoft_xunyou', duration_sec: 20, enabled: true },
  { method: 'microsoft_graph', duration_sec: 20, enabled: true },
  { method: 'microsoft_imap', duration_sec: 20, enabled: false },
]

const METHOD_LABELS: Record<string, string> = {
  microsoft_nerver: 'Nerver 取件',
  microsoft_xunyou: '寻游取件',
  microsoft_graph: 'Graph API',
  microsoft_imap: 'IMAP',
  microsoft_520: '520mail',
  microsoft_outlook_web: 'Outlook Web',
  yydsmail: 'YYDSMail',
}

const METHOD_DETAILS: Record<string, string> = {
  microsoft_nerver: 'cha.nerver.cc — 邮箱+密码+client_id+token',
  microsoft_xunyou: 'xunmail.cn — email+client_id+refresh_token',
  microsoft_graph: 'login.microsoftonline.com — refresh_token → access_token',
  microsoft_imap: 'outlook.office365.com:993 — 密码直连 IMAP',
}

const localSteps = ref<LocalStep[]>([])
const localRepeat = ref(1)
const serverRepeat = ref(1)
const serverStepsSnapshot = ref<LocalStep[]>([])
const loading = ref(false)
const saving = ref(false)
const errorMessage = ref('')

const dirty = computed(() => {
  if (localRepeat.value !== serverRepeat.value) return true
  if (localSteps.value.length !== serverStepsSnapshot.value.length) return true
  for (let i = 0; i < localSteps.value.length; i++) {
    const ls = localSteps.value[i]
    const ss = serverStepsSnapshot.value[i]
    if (!ss || ls.method !== ss.method || ls.duration_sec !== ss.duration_sec || ls.enabled !== ss.enabled) {
      return true
    }
  }
  return false
})

const roundDuration = computed(() =>
  localSteps.value.filter((s) => s.enabled).reduce((sum, s) => sum + s.duration_sec, 0)
)

const totalDuration = computed(() => {
  const rounds = Math.max(1, localRepeat.value + 1)
  return roundDuration.value * rounds
})

const enabledSteps = computed(() => localSteps.value.filter((s) => s.enabled))

function getMethodLabel(method: string): string {
  return METHOD_LABELS[method] || method
}

function getMethodDetail(method: string): string {
  return METHOD_DETAILS[method] || ''
}

function moveStep(index: number, direction: -1 | 1) {
  const steps = localSteps.value
  const target = index + direction
  if (target < 0 || target >= steps.length) return
  const temp = steps[index]
  steps[index] = steps[target]
  steps[target] = temp
}

function cloneSteps(steps: PickupChainStep[]): LocalStep[] {
  return steps.map((s) => ({
    method: s.method,
    duration_sec: s.duration_sec || 20,
    enabled: s.enabled,
  }))
}

function resetToDefaults() {
  localSteps.value = DEFAULT_STEPS.map((s) => ({ ...s }))
  localRepeat.value = 1
}

async function loadConfig() {
  loading.value = true
  errorMessage.value = ''
  try {
    const result = await adminAPI.reauthorize.getPickupConfig()
    localSteps.value = cloneSteps(result.steps)
    localRepeat.value = result.repeat_rounds ?? 1
    serverStepsSnapshot.value = cloneSteps(result.steps)
    serverRepeat.value = localRepeat.value
  } catch (e) {
    errorMessage.value = e instanceof Error ? e.message : String(e)
    localSteps.value = DEFAULT_STEPS.map((s) => ({ ...s }))
    serverStepsSnapshot.value = []
  } finally {
    loading.value = false
  }
}

async function saveConfig() {
  saving.value = true
  errorMessage.value = ''
  try {
    const result = await adminAPI.reauthorize.updatePickupConfig({
      steps: localSteps.value.map((s) => ({
        method: s.method,
        duration_sec: s.duration_sec,
        enabled: s.enabled,
      })),
      repeat_rounds: localRepeat.value,
    })
    localSteps.value = cloneSteps(result.steps)
    localRepeat.value = result.repeat_rounds ?? 1
    serverStepsSnapshot.value = cloneSteps(result.steps)
    serverRepeat.value = localRepeat.value
  } catch (e) {
    errorMessage.value = e instanceof Error ? e.message : String(e)
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  loadConfig()
})
</script>
