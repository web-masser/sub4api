<template>
  <div class="mt-2 max-h-56 max-w-[80vw] overflow-auto rounded-md border border-gray-200 dark:border-dark-600">
    <p v-if="!rows?.length" class="px-2 py-1 text-xs text-gray-500">{{ t('admin.accounts.cursorKeys.unavailable') }}</p>
    <table v-else class="w-full whitespace-nowrap text-left text-xs tabular-nums" :aria-label="t('admin.accounts.cursorKeys.title')">
      <thead class="sticky top-0 bg-gray-50 text-gray-500 dark:bg-dark-800 dark:text-gray-400">
        <tr>
          <th scope="col" class="px-2 py-1 font-medium">Key</th>
          <th scope="col" class="px-2 py-1 font-medium">{{ t('admin.accounts.cursorKeys.window') }}</th>
          <th scope="col" class="px-2 py-1 font-medium">{{ t('admin.accounts.cursorKeys.active') }}</th>
          <th scope="col" class="px-2 py-1 font-medium">{{ t('admin.accounts.cursorKeys.balance') }}</th>
          <th scope="col" class="px-2 py-1 font-medium">{{ t('admin.accounts.cursorKeys.state') }}</th>
        </tr>
      </thead>
      <tbody class="divide-y divide-gray-100 dark:divide-dark-600">
        <tr v-for="(row, index) in rows" :key="index">
          <th scope="row" class="px-2 py-1.5 font-mono font-normal">{{ index + 1 }} · {{ row.masked_key }}</th>
          <td class="px-2 py-1.5">{{ row.requests_last_minute }}/{{ row.requests_per_minute }}</td>
          <td class="px-2 py-1.5">{{ row.active_concurrency }}/{{ row.max_concurrency }}</td>
          <td class="px-2 py-1.5" :title="row.remaining_quota == null ? t('admin.accounts.cursorKeys.balanceHint') : undefined">
            {{ row.remaining_quota ?? t('admin.accounts.cursorKeys.unknown') }}
          </td>
          <td class="px-2 py-1.5 font-medium" :class="colors[row.state]"
              :title="row.key_totals && t('admin.accounts.cursorKeys.sharedUsage', { requests: row.key_totals.requests_last_minute, active: row.key_totals.active_concurrency })">
            {{ t(`admin.accounts.cursorKeys.${row.state}`) }}
            <time v-if="row.cooldown_until" :datetime="row.cooldown_until" :title="new Date(row.cooldown_until).toLocaleString()">
              {{ new Date(row.cooldown_until).toLocaleTimeString() }}
            </time>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-if="stale && rows?.length" class="px-2 py-1 text-xs text-amber-600">{{ t('admin.accounts.cursorKeys.stale') }}</p>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import type { CursorKeyStatus } from '@/utils/cursorKeys'

defineProps<{ rows?: CursorKeyStatus[]; stale?: boolean }>()
const { t } = useI18n()
const colors = {
  ready: 'text-emerald-700 dark:text-emerald-400',
  busy: 'text-sky-700 dark:text-sky-400',
  cooling: 'text-amber-700 dark:text-amber-400',
  disabled: 'text-red-700 dark:text-red-400'
}
</script>
