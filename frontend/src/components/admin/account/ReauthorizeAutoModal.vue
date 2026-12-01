<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.reauthorize.autoTitle')"
    width="normal"
    @close="handleClose"
  >
    <div class="space-y-4">
      <!-- Account Info -->
      <div
        v-if="account"
        class="flex items-center justify-between rounded-xl border border-gray-200 bg-gradient-to-r from-gray-50 to-gray-100 p-3 dark:border-dark-500 dark:from-dark-700 dark:to-dark-600"
      >
        <div class="flex items-center gap-3">
          <div class="flex h-10 w-10 items-center justify-center rounded-lg bg-gradient-to-br from-primary-500 to-primary-600">
            <Icon name="refresh" size="md" class="text-white" :stroke-width="2" />
          </div>
          <div>
            <div class="font-semibold text-gray-900 dark:text-gray-100">{{ account.name }}</div>
            <div class="flex items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
              <span class="rounded bg-gray-200 px-1.5 py-0.5 text-[10px] font-medium uppercase dark:bg-dark-500">
                {{ account.type }}
              </span>
              <span>{{ t('admin.accounts.account') }}</span>
            </div>
          </div>
        </div>
        <span
          :class="[
            'rounded-full px-2.5 py-1 text-xs font-semibold',
            account.status === 'active'
              ? 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-400'
              : 'bg-orange-100 text-orange-700 dark:bg-orange-500/20 dark:text-orange-400'
          ]"
        >
          {{ account.status }}
        </span>
      </div>

      <!-- Auto-match result -->
      <div class="space-y-2">
        <label class="block text-sm font-medium text-gray-700 dark:text-gray-300">
          {{ t('admin.accounts.reauthorize.autoMatchTitle') }}
        </label>

        <!-- Loading state -->
        <div v-if="matchLoading" class="flex items-center gap-2 text-sm text-gray-500 dark:text-gray-400">
          <Icon name="refresh" size="sm" class="animate-spin" :stroke-width="2" />
          {{ t('admin.accounts.reauthorize.autoMatching') }}...
        </div>

        <!-- Matched -->
        <div
          v-else-if="matchResult?.matched"
          class="rounded-xl border border-green-200 bg-green-50 p-4 dark:border-green-500/30 dark:bg-green-500/10"
        >
          <div class="flex items-start gap-3">
            <div class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-green-500">
              <Icon name="check" size="sm" class="text-white" :stroke-width="2.5" />
            </div>
            <div class="space-y-1">
              <div class="text-sm font-semibold text-green-800 dark:text-green-300">
                {{ t('admin.accounts.reauthorize.autoMatchFound') }}
              </div>
              <div class="space-y-0.5 text-xs text-green-700 dark:text-green-400">
                <div>
                  <span class="font-medium">{{ t('admin.accounts.reauthorize.autoMatchMethod') }}:</span>
                  {{ matchResult.method_id }}
                </div>
                <div v-if="matchResult.group">
                  <span class="font-medium">{{ t('admin.accounts.reauthorize.autoMatchGroup') }}:</span>
                  {{ matchResult.group }}
                </div>
                <div v-if="matchResult.pickup_info">
                  <span class="font-medium">{{ t('admin.accounts.reauthorize.autoMatchPickupInfo') }}:</span>
                  <span class="break-all font-mono text-[11px]">{{ matchResult.pickup_info }}</span>
                </div>
              </div>
            </div>
          </div>
        </div>

        <!-- Unmatched -->
        <div
          v-else
          class="rounded-xl border border-orange-200 bg-orange-50 p-4 dark:border-orange-500/30 dark:bg-orange-500/10"
        >
          <div class="flex items-start gap-3">
            <div class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-full bg-orange-500">
              <Icon name="exclamationTriangle" size="sm" class="text-white" :stroke-width="2.5" />
            </div>
            <div>
              <div class="text-sm font-semibold text-orange-800 dark:text-orange-300">
                {{ t('admin.accounts.reauthorize.autoMatchNotFound') }}
              </div>
              <div class="mt-1 text-xs text-orange-700 dark:text-orange-400">
                {{ matchResult?.error || t('admin.accounts.reauthorize.autoMatchNotFoundHint') }}
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Proxy override -->
      <div class="space-y-1.5">
        <label class="block text-sm font-medium text-gray-700 dark:text-gray-300">
          {{ t('admin.accounts.reauthorize.proxyOverride') }}
        </label>
        <select
          v-model="selectedProxyId"
          :disabled="status === 'connecting'"
          class="w-full rounded-lg border border-gray-300 bg-white px-3 py-2 text-sm text-gray-900 focus:border-primary-400 focus:outline-none dark:border-dark-500 dark:bg-dark-700 dark:text-gray-200"
        >
          <option :value="0">{{ t('admin.accounts.reauthorize.proxyRandom') }}</option>
          <option :value="-1">{{ t('admin.accounts.reauthorize.proxyNone') }}</option>
          <option v-for="p in proxyList" :key="p.id" :value="p.id">
            {{ p.name || p.host }} ({{ p.protocol }}://{{ p.host }}:{{ p.port }})
          </option>
        </select>
        <p class="text-xs text-gray-400 dark:text-gray-500">
          {{ t('admin.accounts.reauthorize.proxyHint') }}
        </p>
      </div>

      <!-- Realtime authorization log -->
      <div class="group relative">
        <div
          ref="terminalRef"
          class="max-h-[260px] min-h-[140px] overflow-y-auto rounded-xl border border-gray-700 bg-gray-900 p-4 font-mono text-sm dark:border-dark-800 dark:bg-black"
        >
          <div v-if="status === 'idle'" class="flex items-center gap-2 text-gray-500">
            <Icon name="play" size="sm" :stroke-width="2" />
            <span>{{ t('admin.accounts.reauthorize.realtimeLog') }}</span>
          </div>
          <div v-for="(line, index) in outputLines" :key="index" :class="line.class">
            <span v-if="line.time" class="mr-1 text-gray-600">{{ line.time }}</span>{{ line.text }}
          </div>
          <div
            v-if="status === 'success'"
            class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-green-400"
          >
            <Icon name="check" size="sm" :stroke-width="2" />
            <span>{{ t('admin.accounts.reauthorize.success') }}</span>
          </div>
          <div
            v-else-if="status === 'error'"
            class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-red-400"
          >
            <Icon name="x" size="sm" :stroke-width="2" />
            <span>{{ errorMessage }}</span>
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <div class="flex justify-end gap-3">
        <button
          @click="handleClose"
          class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500"
        >
          {{ t('common.close') }}
        </button>
        <button
          @click="startAuthorize"
          :disabled="!canStart"
          :class="[
            'flex items-center gap-2 rounded-lg px-4 py-2 text-sm font-medium transition-all',
            !canStart
              ? 'cursor-not-allowed bg-primary-400 text-white'
              : status === 'success'
                ? 'bg-green-500 text-white hover:bg-green-600'
                : status === 'error'
                  ? 'bg-orange-500 text-white hover:bg-orange-600'
                  : 'bg-primary-500 text-white hover:bg-primary-600'
          ]"
        >
          <Icon v-if="status === 'connecting'" name="refresh" size="sm" class="animate-spin" :stroke-width="2" />
          <Icon v-else name="play" size="sm" :stroke-width="2" />
          <span>
            {{
              status === 'connecting'
                ? t('admin.accounts.reauthorize.running')
                : status === 'idle'
                  ? t('admin.accounts.reauthorize.start')
                  : t('admin.accounts.reauthorize.retry')
            }}
          </span>
        </button>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch, nextTick } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { Icon } from '@/components/icons'
import { buildApiUrl } from '@/api/client'
import { ADMIN_UI_REQUEST_HEADER } from '@/api/adminUIRequest'
import { adminAPI } from '@/api/admin'
import type { ReauthorizeMatchResult } from '@/api/admin/reauthorize'
import type { Account, Proxy } from '@/types'

const { t } = useI18n()

interface OutputLine {
  text: string
  time: string
  class: string
}

const props = defineProps<{
  show: boolean
  account: Account | null
}>()

const emit = defineEmits<{
  (e: 'close'): void
  (e: 'reauthorized', account: Account): void
}>()

const terminalRef = ref<HTMLElement | null>(null)
const status = ref<'idle' | 'connecting' | 'success' | 'error'>('idle')
const outputLines = ref<OutputLine[]>([])
const errorMessage = ref('')
const matchResult = ref<ReauthorizeMatchResult | null>(null)
const matchLoading = ref(false)
const selectedProxyId = ref(0) // 0=random, -1=none, >0=specific proxy id
const proxyList = ref<Proxy[]>([])
let abortController: AbortController | null = null

const canStart = computed(() => {
  if (status.value === 'connecting') return false
  if (matchLoading.value) return false
  return Boolean(matchResult.value?.matched)
})

// Resolve selected proxy ID to a URL string (host:port[:user:pass]).
const resolvedProxy = computed(() => {
  const id = selectedProxyId.value
  if (id === -1) return '__none__' // no proxy sentinel
  if (id === 0) return ''          // random (empty = backend picks from proxy pool)
  const p = proxyList.value.find((x) => x.id === id)
  if (!p) return ''
  let url = `${p.protocol}://${p.host}:${p.port}`
  if (p.username && p.password) url = `${p.protocol}://${p.username}:${p.password}@${p.host}:${p.port}`
  return url
})

const resetState = () => {
  status.value = 'idle'
  outputLines.value = []
  errorMessage.value = ''
  // Note: matchResult is intentionally NOT cleared here — it holds the valid
  // auto-match preview loaded when the modal opened.
}

const loadProxies = async () => {
  try {
    const all = await adminAPI.proxies.getAll()
    proxyList.value = all.filter((p) => p.status === 'active')
  } catch {
    proxyList.value = []
  }
}

const scrollToBottom = async () => {
  await nextTick()
  if (terminalRef.value) {
    terminalRef.value.scrollTop = terminalRef.value.scrollHeight
  }
}

const addLine = (text: string, level?: string) => {
  const classMap: Record<string, string> = {
    info: 'text-cyan-300',
    debug: 'text-gray-500',
    warn: 'text-yellow-300',
    error: 'text-red-400',
    success: 'text-green-400'
  }
  const time = new Date().toLocaleTimeString()
  outputLines.value.push({ text, time, class: classMap[level || 'info'] || 'text-gray-300' })
  scrollToBottom()
}

const abortStream = () => {
  if (abortController) {
    abortController.abort()
    abortController = null
  }
}

const handleClose = () => {
  abortStream()
  emit('close')
}

const loadMatch = async () => {
  if (!props.account) return
  matchLoading.value = true
  matchResult.value = null
  try {
    matchResult.value = await adminAPI.reauthorize.getReauthorizeMatch(props.account.id)
  } catch (e) {
    matchResult.value = {
      matched: false,
      error: e instanceof Error ? e.message : t('common.unknownError')
    }
  } finally {
    matchLoading.value = false
  }
}

watch(
  () => props.show,
  async (newVal) => {
    if (newVal && props.account) {
      resetState()
      selectedProxyId.value = 0
      await Promise.all([loadMatch(), loadProxies()])
    } else {
      abortStream()
    }
  }
)

const startAuthorize = async () => {
  if (!props.account || !canStart.value) return

  resetState()
  status.value = 'connecting'
  addLine(t('admin.accounts.reauthorize.title') + ' ' + props.account.name, 'debug')
  addLine('method=auto', 'debug')
  if (selectedProxyId.value === -1) {
    addLine('proxy=direct (no proxy)', 'debug')
  } else if (selectedProxyId.value === 0) {
    addLine('proxy=random (from IP management)', 'debug')
  } else {
    addLine(`proxy=${resolvedProxy.value}`, 'debug')
  }

  abortStream()
  abortController = new AbortController()

  try {
    const url = buildApiUrl(`/admin/accounts/${props.account.id}/reauthorize`)
    const body: Record<string, unknown> = { method: 'auto' }
    if (selectedProxyId.value === -1) {
      body.proxy = '__none__'
    } else if (selectedProxyId.value === 0 && proxyList.value.length > 0) {
      // Random: pick one from active proxies at submit time
      const idx = Math.floor(Math.random() * proxyList.value.length)
      const p = proxyList.value[idx]
      let proxyUrl = `${p.protocol}://${p.host}:${p.port}`
      if (p.username && p.password) proxyUrl = `${p.protocol}://${p.username}:${p.password}@${p.host}:${p.port}`
      body.proxy = proxyUrl
    } else if (resolvedProxy.value && resolvedProxy.value !== '__none__') {
      body.proxy = resolvedProxy.value
    }
    // If proxyVal is '' (random), omit proxy → backend falls through to account/default
    const response = await fetch(url, {
      method: 'POST',
      headers: {
        Authorization: `Bearer ${localStorage.getItem('auth_token')}`,
        'Content-Type': 'application/json',
        [ADMIN_UI_REQUEST_HEADER]: '1'
      },
      body: JSON.stringify(body),
      signal: abortController.signal
    })

    if (!response.ok) {
      let msg = `HTTP error! status: ${response.status}`
      try {
        const body = await response.json()
        if (body?.error || body?.message) msg = body.error || body.message
      } catch {
        /* ignore */
      }
      throw new Error(msg)
    }

    const reader = response.body?.getReader()
    if (!reader) throw new Error('No response stream')

    const decoder = new TextDecoder()
    let buffer = ''
    let currentEvent = ''

    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      const lines = buffer.split('\n')
      buffer = lines.pop() || ''
      for (const line of lines) {
        const trimmed = line.trim()
        if (!trimmed) {
          currentEvent = ''
          continue
        }
        if (trimmed.startsWith('event:')) {
          currentEvent = trimmed.slice(6).trim()
          continue
        }
        if (trimmed.startsWith('data:')) {
          const jsonStr = trimmed.slice(5).trim()
          if (!jsonStr) continue
          try {
            if (currentEvent === 'result') {
              const result = JSON.parse(jsonStr)
              if (result.success) {
                status.value = 'success'
                addLine(t('admin.accounts.reauthorize.success'), 'success')
                emit('reauthorized', props.account)
              } else {
                status.value = 'error'
                errorMessage.value = result.error || t('admin.accounts.reauthorize.failed')
                addLine(t('admin.accounts.reauthorize.failed') + ': ' + errorMessage.value, 'error')
              }
            } else {
              const entry = JSON.parse(jsonStr)
              addLine(entry.message || jsonStr, entry.level)
            }
          } catch (e) {
            addLine(jsonStr, 'debug')
          }
        }
      }
    }
    if (status.value === 'connecting') {
      status.value = 'error'
      errorMessage.value = t('admin.accounts.reauthorize.failed')
    }
  } catch (error: unknown) {
    if (error instanceof DOMException && error.name === 'AbortError') {
      status.value = 'idle'
      return
    }
    status.value = 'error'
    const msg = error instanceof Error ? error.message : t('common.unknownError')
    errorMessage.value = msg
    addLine(msg, 'error')
  }
}
</script>
