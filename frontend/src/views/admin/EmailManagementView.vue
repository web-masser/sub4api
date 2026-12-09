<template>
  <AppLayout>
    <div class="w-full min-w-0 max-w-none space-y-4">
      <div class="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 class="text-lg font-bold text-gray-900 dark:text-white">
            {{ t('admin.emails.title') }}
          </h1>
          <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
            {{ t('admin.emails.description') }}
          </p>
        </div>
        <div class="flex flex-wrap gap-2">
          <label v-if="activeTab === '2fa'" class="flex min-w-[280px] max-w-xl items-center gap-2 text-xs text-gray-600 dark:text-gray-300">
            <span class="whitespace-nowrap">{{ t('admin.emails.change2FAProxy') }}</span>
            <select v-model="change2FAProxyId" class="input min-w-0 flex-1 py-1 text-xs">
              <option :value="0">{{ t('admin.emails.change2FAProxyRandom') }}</option>
              <option :value="-1">{{ t('admin.emails.change2FAProxyNone') }}</option>
              <option v-for="p in change2FAProxyList" :key="p.id" :value="p.id">
                {{ p.name || p.host }} ({{ p.protocol }}://{{ p.host }}:{{ p.port }})
              </option>
            </select>
          </label>
          <button class="btn btn-secondary" :disabled="loading || batchRefreshing || clearingBatchId !== null" @click="() => load()">
            <Icon name="refresh" size="md" :class="loading ? 'animate-spin' : ''" />
            <span class="ml-1.5">{{ t('common.refresh') }}</span>
          </button>
          <button
            v-if="activeTab === 'ac' || activeTab === 'camodel'"
            class="btn btn-secondary"
            :disabled="loading || batchRefreshing || items.length === 0"
            @click="refreshAllRedeemable"
          >
            <Icon name="refresh" size="md" :class="batchRefreshing ? 'animate-spin' : ''" />
            <span class="ml-1.5">{{ activeTab === 'camodel' ? t('admin.emails.refreshAllCamodel') : t('admin.emails.refreshAllAc') }}</span>
          </button>
          <button v-if="activeTab !== 'pickup'" class="btn btn-secondary" :disabled="loading || batchRefreshing || clearingBatchId !== null || items.length === 0" @click="askClear">
            <Icon name="trash" size="md" />
            <span class="ml-1.5">{{ t('admin.emails.clearTab') }}</span>
          </button>
          <button v-if="activeTab !== 'pickup'" class="btn btn-secondary" :disabled="loading || batchRefreshing || clearingBatchId !== null || totalRecordCount === 0" @click="askClearAll">
            <Icon name="trash" size="md" />
            <span class="ml-1.5">{{ t('admin.emails.clearAll') }}</span>
          </button>
        </div>
      </div>

      <div class="flex flex-wrap gap-1 rounded-xl border border-gray-200 bg-gray-50 p-1 dark:border-dark-600 dark:bg-dark-800/60" role="tablist">
        <button
          v-for="entry in tabEntries"
          :key="entry.key"
          type="button"
          role="tab"
          :aria-selected="activeTab === entry.key"
          :class="[
            'rounded-lg px-4 py-2 text-sm font-medium transition-colors',
            activeTab === entry.key
              ? 'bg-white text-primary-600 shadow-sm dark:bg-dark-700 dark:text-primary-400'
              : 'text-gray-600 hover:bg-white/70 hover:text-gray-900 dark:text-gray-300 dark:hover:bg-dark-700/70 dark:hover:text-white'
          ]"
          @click="activeTab = entry.key"
        >
          {{ entry.label }}
          <span class="ml-1 text-xs opacity-60">({{ counts[entry.key] ?? 0 }})</span>
        </button>
      </div>

      <!-- Pickup config panel -->
      <div v-if="activeTab === 'pickup'" class="card p-4">
        <EmailPickupConfig />
      </div>

      <div v-if="activeTab === 'kyon888'" class="card space-y-3 p-4">
        <div class="flex flex-wrap items-start justify-between gap-2">
          <div>
            <h2 class="text-sm font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.emails.kyon888ConfigTitle') }}</h2>
            <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.emails.kyon888ConfigDesc') }}</p>
          </div>
          <span
            :class="kyon888ConfigConfigured
              ? 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-400'
              : 'bg-yellow-100 text-yellow-700 dark:bg-yellow-500/20 dark:text-yellow-400'"
            class="rounded-full px-2 py-0.5 text-xs font-medium"
          >
            {{ kyon888ConfigConfigured ? t('admin.emails.kyon888ConfigStatusConfigured') : t('admin.emails.kyon888ConfigStatusMissing') }}
          </span>
        </div>
        <div class="grid max-w-3xl gap-3 sm:grid-cols-[minmax(0,1fr)_150px]">
          <label class="space-y-1">
            <span class="text-xs font-medium text-gray-500 dark:text-gray-400">{{ t('admin.emails.kyon888Cdk') }}</span>
            <input
              v-model="kyon888ConfigCDK"
              type="password"
              autocomplete="new-password"
              class="input w-full font-mono text-sm"
              :placeholder="t('admin.emails.kyon888CdkPlaceholder')"
              :disabled="kyon888ConfigLoading || kyon888ConfigSaving || batchAuthStatus === 'connecting' || singleAuthStatus === 'connecting'"
            />
          </label>
          <label class="space-y-1">
            <span class="text-xs font-medium text-gray-500 dark:text-gray-400">{{ t('admin.emails.kyon888Country') }}</span>
            <input
              v-model="kyon888ConfigCountry"
              type="text"
              maxlength="16"
              class="input w-full text-sm uppercase"
              :placeholder="t('admin.emails.kyon888CountryPlaceholder')"
              :disabled="kyon888ConfigLoading || kyon888ConfigSaving || batchAuthStatus === 'connecting' || singleAuthStatus === 'connecting'"
            />
          </label>
        </div>
        <div class="border-t border-gray-100 pt-3 dark:border-dark-600">
          <div class="mb-2 flex flex-wrap items-center justify-between gap-2">
            <div class="text-xs font-medium text-gray-500 dark:text-gray-400">
              {{ t('admin.emails.kyon888QuotaTitle') }}
            </div>
            <button
              type="button"
              class="btn btn-secondary py-1.5 text-xs"
              :disabled="kyon888QuotaLoading || !kyon888ConfigConfigured"
              @click="refreshKyon888Quota(false)"
            >
              <Icon name="refresh" size="sm" :class="kyon888QuotaLoading ? 'animate-spin' : ''" />
              <span class="ml-1">{{ kyon888QuotaLoading ? t('common.loading') : t('common.refresh') }}</span>
            </button>
          </div>
          <div v-if="!kyon888ConfigConfigured" class="text-xs text-yellow-700 dark:text-yellow-400">
            {{ t('admin.emails.kyon888QuotaUnavailable') }}
          </div>
          <div v-else class="space-y-2">
            <div class="grid max-w-3xl gap-x-6 gap-y-2 text-sm sm:grid-cols-3">
              <div>
                <div class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.emails.kyon888QuotaRemaining') }}</div>
                <div class="font-semibold text-gray-900 dark:text-gray-100">{{ kyon888Quota ? kyon888Quota.remaining : '-' }}</div>
              </div>
              <div>
                <div class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.emails.kyon888QuotaTotal') }}</div>
                <div class="font-semibold text-gray-900 dark:text-gray-100">{{ kyon888Quota ? kyon888Quota.quota : '-' }}</div>
              </div>
              <div>
                <div class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.emails.kyon888QuotaUsed') }}</div>
                <div class="font-semibold text-gray-900 dark:text-gray-100">{{ kyon888Quota ? kyon888Quota.used : '-' }}</div>
              </div>
            </div>
            <div class="h-1.5 max-w-3xl overflow-hidden rounded-full bg-gray-100 dark:bg-dark-700">
              <div class="h-full bg-primary-500 transition-all" :style="{ width: `${kyon888QuotaUsagePercent}%` }"></div>
            </div>
            <div class="flex flex-wrap gap-x-3 gap-y-1 text-xs text-gray-500 dark:text-gray-400">
              <span>{{ t('admin.emails.kyon888QuotaCheckedAt') }}: {{ formatDate(kyon888Quota?.checked_at) }}</span>
              <span v-if="kyon888QuotaError" class="text-red-600 dark:text-red-400">{{ kyon888QuotaError }}</span>
            </div>
          </div>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button
            type="button"
            class="btn btn-primary"
            :disabled="kyon888ConfigLoading || kyon888ConfigSaving || batchAuthStatus === 'connecting' || singleAuthStatus === 'connecting'"
            @click="saveKyon888Config"
          >
            <Icon name="check" size="md" :class="kyon888ConfigSaving ? 'animate-pulse' : ''" />
            <span class="ml-1.5">{{ kyon888ConfigSaving ? t('common.saving') : t('admin.emails.kyon888ConfigSave') }}</span>
          </button>
        </div>
      </div>

      <div v-if="activeTab !== 'pickup'" class="card space-y-3 p-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 class="text-sm font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.emails.importTitle') }}</h2>
            <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ importHint }}</p>
          </div>
          <label class="btn btn-secondary cursor-pointer">
            <Icon name="upload" size="md" />
            <span class="ml-1.5">{{ t('admin.emails.chooseFile') }}</span>
            <input ref="fileInput" class="hidden" type="file" accept=".txt,.csv,.json,text/plain,text/csv,application/json" @change="onFileChange" />
          </label>
        </div>
        <textarea
          v-model="importText"
          rows="7"
          class="input min-h-[150px] w-full resize-y font-mono text-sm"
          :placeholder="importPlaceholder"
          :aria-label="t('admin.emails.importContent')"
        ></textarea>
        <label class="block max-w-xl space-y-1">
          <span class="text-xs font-medium text-gray-500 dark:text-gray-400">{{ t('admin.emails.batchName') }}</span>
          <input
            v-model="batchName"
            type="text"
            class="input w-full text-sm"
            :placeholder="t('admin.emails.batchNamePlaceholder')"
            :disabled="importing"
            maxlength="100"
          />
        </label>
        <div class="flex flex-wrap items-center gap-2">
          <button class="btn btn-primary" :disabled="importing || batchRefreshing || clearingBatchId !== null || !importText.trim()" @click="doImport">
            <Icon name="plus" size="md" />
            <span class="ml-1.5">{{ importing ? t('common.loading') : t('admin.emails.importButton') }}</span>
          </button>
          <button v-if="importText" class="btn btn-secondary" type="button" :disabled="importing" @click="importText = ''">
            {{ t('common.reset') }}
          </button>
          <span v-if="lastImported !== null" class="text-xs text-green-600 dark:text-green-400">
            {{ t('admin.emails.importedCount', { count: lastImported }) }}
          </span>
        </div>
      </div>

      <!-- Broken duplicate table from a previous merge; kept out of the compiled template. -->
      <!--
      <div v-if="activeTab !== 'pickup'" class="card overflow-hidden">
      <div v-if="activeTab !== 'pickup'" class="card overflow-visible">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-gray-100 px-4 py-3 dark:border-dark-600">
          <h2 class="text-sm font-semibold text-gray-900 dark:text-gray-100">
            {{ activeTabLabel }}
            <span class="ml-1 text-xs font-normal text-gray-500">({{ total }})</span>
          </h2>
          <div class="flex flex-wrap items-center gap-2">
            <label v-if="activeTab === '2fa'" class="flex items-center gap-2 text-xs text-gray-600 dark:text-gray-300">
              <span class="whitespace-nowrap">{{ t('admin.emails.change2FAProxy') }}</span>
              <select
                v-model="change2FAProxyId"
                class="input min-w-[240px] py-1 text-xs"
              >
                <option :value="0">{{ t('admin.emails.change2FAProxyRandom') }}</option>
                <option :value="-1">{{ t('admin.emails.change2FAProxyNone') }}</option>
                <option v-for="p in change2FAProxyList" :key="p.id" :value="p.id">
                  {{ p.name || p.host }} ({{ p.protocol }}://{{ p.host }}:{{ p.port }})
                </option>
              </select>
            </label>
            <span v-if="errorMessage" class="text-xs text-red-600 dark:text-red-400">{{ errorMessage }}</span>
          </div>
        </div>

        <div v-if="loading" class="py-12 text-center text-sm text-gray-500 dark:text-gray-400">
          {{ t('common.loading') }}
        </div>
        <div v-else-if="items.length === 0" class="py-12 text-center text-sm text-gray-500 dark:text-gray-400">
          {{ t('admin.emails.empty') }}
        </div>
        <div v-else class="space-y-4 p-4">
          <section
            v-for="batch in groupedBatches"
            :key="batch.id"
            class="overflow-hidden rounded-xl border border-gray-200 dark:border-dark-600"
            class="overflow-visible rounded-xl border border-gray-200 dark:border-dark-600"
          >
            <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 bg-gray-50 px-4 py-3 dark:border-dark-600 dark:bg-dark-800/70">
              <div class="min-w-0">
                <h3 class="truncate text-sm font-semibold text-gray-900 dark:text-gray-100">
                  {{ batchTitle(batch) }}
                </h3>
                <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
                  {{ t('admin.emails.batchSummary', { count: batch.items.length, time: formatDate(batch.createdAt) }) }}
                </p>
              </div>
              <div class="flex items-center gap-2">
                <button
                  type="button"
                  class="btn btn-primary btn-sm"
                  :disabled="loading || batchRefreshing || batchAuthId === batch.id || (activeTab === 'kyon888' && !kyon888ConfigConfigured)"
                  @click="startBatchAuth(batch)"
                >
                  <Icon name="play" size="sm" :class="batchAuthId === batch.id ? 'animate-spin' : ''" />
                  <span class="ml-1">{{ t('admin.emails.batchReauthorize') }}</span>
                </button>
                <button
                  type="button"
                  class="btn btn-secondary btn-sm"
                  :disabled="loading || batchRefreshing || clearingBatchId === batch.id"
                  @click="askClearBatch(batch)"
                >
                  <Icon name="trash" size="sm" :class="clearingBatchId === batch.id ? 'animate-spin' : ''" />
                  <span class="ml-1">{{ t('admin.emails.clearBatch') }}</span>
                </button>
              </div>
            </div>

            <div class="overflow-x-auto">
              <table class="w-full text-sm" :class="activeTab === '2fa' ? 'min-w-[1600px]' : 'min-w-[1200px]'">
                <thead>
                  <tr class="border-b border-gray-200 text-left text-xs uppercase tracking-wide text-gray-500 dark:border-dark-600 dark:text-gray-400">
                    <th class="px-4 py-2">#</th>
                    <th class="px-4 py-2">{{ primaryHeader }}</th>
                    <th v-if="isCodeTab" class="px-4 py-2">{{ t('common.email') }}</th>
                    <th v-if="activeTab === 'kyon888'" class="px-4 py-2">{{ t('admin.emails.phone') }}</th>
                    <th v-if="activeTab === 'kyon888'" class="px-4 py-2">{{ t('admin.emails.chatgptAccountId') }}</th>
                    <th v-if="activeTab !== 'kyon888'" class="px-4 py-2">{{ secondaryHeader }}</th>
                    <th v-if="activeTab === '2fa'" class="px-4 py-2">{{ t('admin.emails.totpLiveCode') }}</th>
                    <th v-if="activeTab === '2fa'" class="px-4 py-2">{{ t('admin.emails.totpRunStatus') }}</th>
                    <th class="px-4 py-2">{{ t('admin.emails.status') }}</th>
                    <th class="px-4 py-2">{{ t('admin.emails.authStatus') }}</th>
                    <th class="px-4 py-2">{{ t('admin.emails.json') }}</th>
                    <th class="px-4 py-2">{{ t('admin.emails.createdAt') }}</th>
                    <th class="px-4 py-2 text-right">{{ t('common.actions') }}</th>
                  </tr>
                </thead>
            <div class="w-full overflow-x-auto">
            <div class="w-full overflow-x-auto">
              <table class="w-max min-w-full table-auto text-sm">
                <thead class="bg-gray-50 dark:bg-dark-800">
                  <tr class="border-b border-gray-200 text-left text-xs font-medium tracking-wide text-gray-500 dark:border-dark-600 dark:text-gray-400">
                    <th class="whitespace-nowrap px-4 py-2">#</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ primaryHeader }}</th>
                    <th v-if="isCodeTab" class="whitespace-nowrap px-4 py-2">{{ t('common.email') }}</th>
                    <th v-if="activeTab === 'kyon888'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.phone') }}</th>
                    <th v-if="activeTab === 'kyon888'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.chatgptAccountId') }}</th>
                    <th v-if="activeTab !== 'kyon888'" class="whitespace-nowrap px-4 py-2">{{ secondaryHeader }}</th>
                    <th v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.totpLiveCode') }}</th>
                    <th v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.totpRunStatus') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.status') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.authStatus') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.json') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.createdAt') }}</th>
                    <th class="email-actions sticky right-0 z-20 whitespace-nowrap bg-gray-50 px-4 py-2 text-right shadow-[-8px_0_8px_-8px_rgba(0,0,0,0.18)] dark:bg-dark-800">{{ t('common.actions') }}</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(row, index) in batch.items" :key="recordKey(row, index)" class="border-b border-gray-100 last:border-0 dark:border-dark-700">
                    <td class="whitespace-nowrap px-4 py-3 text-gray-500 dark:text-gray-400">{{ index + 1 }}</td>
                    <td class="max-w-[260px] truncate px-4 py-3 font-mono text-gray-900 dark:text-gray-100" :title="primaryValue(row)">
                      {{ primaryValue(row) || '-' }}
                    </td>
                    <td
                      v-if="isCodeTab"
                      class="max-w-[260px] truncate px-4 py-3 font-mono text-gray-900 dark:text-gray-100"
                      :title="acEmailValue(row)"
                    >
                      {{ acEmailValue(row) || '-' }}
                    </td>
                    <td v-if="activeTab === 'kyon888'" class="max-w-[220px] truncate px-4 py-3 font-mono text-xs text-gray-600 dark:text-gray-300" :title="String(row.phone || '')">
                      {{ row.phone || '-' }}
                    </td>
                    <td v-if="activeTab === 'kyon888'" class="max-w-[280px] truncate px-4 py-3 font-mono text-xs text-gray-600 dark:text-gray-300" :title="String(row.chatgpt_account_id || '')">
                      {{ row.chatgpt_account_id || '-' }}
                    </td>
                    <td v-if="activeTab !== 'kyon888'" class="max-w-[280px] truncate px-4 py-3 font-mono text-xs text-gray-600 dark:text-gray-300" :title="secondaryValue(row)">
                      {{ secondaryValue(row) || '-' }}
                    </td>
                    <td v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-3">
                      <div class="font-mono text-base font-semibold tracking-widest text-gray-900 dark:text-gray-100">
                        {{ liveTotpCode(row) }}
                      </div>
                      <div class="mt-0.5 text-xs text-gray-500 dark:text-gray-400">
                        {{ t('admin.emails.totpCountdown', { seconds: totpCountdown }) }}
                      </div>
                      <div class="mt-1 max-w-[220px] truncate font-mono text-[11px] text-gray-500 dark:text-gray-400" :title="String(row.totp_secret || '')">
                        {{ t('admin.emails.totpSecret') }}: {{ row.totp_secret || '-' }}
                      </div>
                    </td>
                    <td v-if="activeTab === '2fa'" class="px-4 py-3">
                    <td v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-3">
                    <td v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-3 align-top">
                      <span :class="totpRunClass(row)" class="rounded-full px-2 py-0.5 text-xs font-medium">
                        {{ totpRunLabel(row) }}
                      </span>
                      <div v-if="row.totp_plan" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ String(row.totp_plan).toUpperCase() }}</div>
                      <div v-if="row.totp_changed_at" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ formatDate(row.totp_changed_at) }}</div>
                      <div v-if="row.totp_error" class="mt-1 max-w-[180px] truncate text-xs text-red-500" :title="String(row.totp_error)">{{ row.totp_error }}</div>
                    </td>
                    <td class="px-4 py-3">
                      <span :class="statusClass(row)" class="rounded-full px-2 py-0.5 text-xs font-medium">
                    <td class="whitespace-nowrap px-4 py-3">
                      <span :class="statusClass(row)" class="rounded-full px-2 py-0.5 text-xs font-medium">
                    <td class="whitespace-nowrap px-4 py-3 align-top">
                      <span :class="statusClass(row)" class="rounded-full px-2 py-0.5 text-xs font-medium">
                        {{ statusLabel(row) }}
                      </span>
                      <div v-if="row.error" class="mt-1 max-w-[180px] truncate text-xs text-red-500" :title="String(row.error)">{{ row.error }}</div>
                    </td>
                    <td class="px-4 py-3">
                      <span
                        :class="[
                    <td class="whitespace-nowrap px-4 py-3">
                      <span
                        :class="[
                    <td class="whitespace-nowrap px-4 py-3 align-top">
                      <span
                        :class="[
                          'rounded-full px-2 py-0.5 text-xs font-medium',
                          row.auth_status === 'authorized'
                            ? 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-400'
                            : row.auth_status === 'failed'
                              ? 'bg-red-100 text-red-700 dark:bg-red-500/20 dark:text-red-400'
                              : 'bg-gray-100 text-gray-700 dark:bg-dark-600 dark:text-gray-400'
                        ]"
                      >
                        {{ row.auth_status === 'authorized' ? t('admin.emails.authAuthorized') : row.auth_status === 'failed' ? t('admin.emails.authFailed') : t('admin.emails.authPending') }}
                      </span>
                      <div v-if="row.auth_error" class="mt-1 max-w-[180px] truncate text-xs text-red-500" :title="String(row.auth_error)">{{ row.auth_error }}</div>
                    </td>
                    <td class="max-w-[220px] px-4 py-3">
                      <code class="block truncate text-[11px] text-gray-500 dark:text-gray-400">{{ compactJson(row) }}</code>
                      <button type="button" class="mt-1 text-xs text-primary-600 hover:underline dark:text-primary-400" @click="openDetails(row)">
                        {{ t('admin.emails.viewJson') }}
                      </button>
                    </td>
                    <td class="whitespace-nowrap px-4 py-3 text-xs text-gray-500 dark:text-gray-400">{{ formatDate(row.created_at) }}</td>
                    <td class="px-4 py-3">
                      <div class="flex items-center justify-end gap-1 whitespace-nowrap">
                        <button
                          v-if="activeTab === '2fa'"
                          type="button"
                          class="btn btn-secondary btn-sm"
                          :disabled="batchRefreshing || clearingBatchId !== null || rowAuthId === row.id || rowChange2FAId === row.id || !row.totp_secret"
                          :title="t('admin.emails.change2FA')"
                          @click="startChange2FA(row)"
                        >
                          <Icon name="key" size="sm" :class="rowChange2FAId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1 hidden lg:inline">{{ t('admin.emails.change2FA') }}</span>
                        </button>
                        <button
                          type="button"
                          class="btn btn-secondary btn-sm"
                          :disabled="batchRefreshing || clearingBatchId !== null || rowAuthId === row.id || rowChange2FAId === row.id || (row.type === 'kyon888' && !kyon888ConfigConfigured)"
                          :title="t('admin.emails.reauthorize')"
                          @click="startSingleAuth(row)"
                        >
                          <Icon name="refresh" size="sm" :class="rowAuthId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1 hidden lg:inline">{{ t('admin.emails.reauthorize') }}</span>
                        </button>
                        <button v-if="isCodeTab" type="button" class="btn btn-secondary btn-sm" :disabled="batchRefreshing || clearingBatchId !== null || refreshingId === row.id" :title="t('admin.emails.refreshAc')" @click="refreshAc(row)">
                          <Icon name="refresh" size="sm" :class="refreshingId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1 hidden lg:inline">{{ t('admin.emails.refreshAc') }}</span>
                        </button>
                        <button type="button" class="btn btn-secondary btn-sm" :disabled="batchRefreshing || clearingBatchId !== null" :title="t('common.delete')" @click="askDelete(row)">
                          <Icon name="trash" size="sm" />
                          <span class="ml-1 hidden lg:inline">{{ t('common.delete') }}</span>
                        </button>
                      </div>
                    </td>
                    <td class="whitespace-nowrap px-4 py-3">
                    <td class="whitespace-nowrap px-4 py-3">
                      <button type="button" class="text-xs text-primary-600 hover:underline dark:text-primary-400" @click="openDetails(row)">
                        {{ t('admin.emails.viewJson') }}
                      </button>
                    </td>
                    <td class="whitespace-nowrap px-4 py-3 text-xs text-gray-500 dark:text-gray-400">{{ formatDate(row.created_at) }}</td>
                    <td class="sticky right-0 z-10 whitespace-nowrap bg-white px-4 py-3 shadow-[-8px_0_8px_-8px_rgba(0,0,0,0.18)] dark:bg-dark-800">
                      <div class="flex items-center justify-end gap-1 whitespace-nowrap">
                        <button
                          v-if="activeTab === '2fa'"
                          type="button"
                          class="btn btn-secondary btn-sm"
                          :disabled="batchRefreshing || clearingBatchId !== null || rowAuthId === row.id || rowChange2FAId === row.id || !row.totp_secret"
                          :title="t('admin.emails.change2FA')"
                          @click="startChange2FA(row)"
                        >
                          <Icon name="key" size="sm" :class="rowChange2FAId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1">{{ t('admin.emails.change2FA') }}</span>
                        </button>
                        <button
                          type="button"
                          class="btn btn-secondary btn-sm"
                          :disabled="batchRefreshing || clearingBatchId !== null || rowAuthId === row.id || rowChange2FAId === row.id || (row.type === 'kyon888' && !kyon888ConfigConfigured)"
                          :title="t('admin.emails.reauthorize')"
                          @click="startSingleAuth(row)"
                        >
                          <Icon name="refresh" size="sm" :class="rowAuthId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1">{{ t('admin.emails.reauthorize') }}</span>
                        </button>
                        <button v-if="isCodeTab" type="button" class="btn btn-secondary btn-sm" :disabled="batchRefreshing || clearingBatchId !== null || refreshingId === row.id" :title="t('admin.emails.refreshAc')" @click="refreshAc(row)">
                          <Icon name="refresh" size="sm" :class="refreshingId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1">{{ t('admin.emails.refreshAc') }}</span>
                        </button>
                        <button type="button" class="btn btn-secondary btn-sm" :disabled="batchRefreshing || clearingBatchId !== null" :title="t('common.delete')" @click="askDelete(row)">
                          <Icon name="trash" size="sm" />
                          <span class="ml-1">{{ t('common.delete') }}</span>
                        </button>
                      </div>
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>
          </section>
        </div>
      </div>
      -->
      <div v-if="activeTab !== 'pickup'" class="card min-w-0 overflow-visible">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-gray-100 px-4 py-3 dark:border-dark-600">
          <h2 class="text-sm font-semibold text-gray-900 dark:text-gray-100">
            {{ activeTabLabel }}
            <span class="ml-1 text-xs font-normal text-gray-500">({{ total }})</span>
          </h2>
          <span v-if="errorMessage" class="text-xs text-red-600 dark:text-red-400">{{ errorMessage }}</span>
        </div>

        <div v-if="loading" class="py-12 text-center text-sm text-gray-500 dark:text-gray-400">
          {{ t('common.loading') }}
        </div>
        <div v-else-if="items.length === 0" class="py-12 text-center text-sm text-gray-500 dark:text-gray-400">
          {{ t('admin.emails.empty') }}
        </div>
        <div v-else class="space-y-4 p-4">
          <section
            v-for="batch in groupedBatches"
            :key="batch.id"
            class="overflow-visible rounded-xl border border-gray-200 dark:border-dark-600"
          >
            <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 bg-gray-50 px-4 py-3 dark:border-dark-600 dark:bg-dark-800/70">
              <div class="min-w-0">
                <h3 class="truncate text-sm font-semibold text-gray-900 dark:text-gray-100">
                  {{ batchTitle(batch) }}
                </h3>
                <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
                  {{ t('admin.emails.batchSummary', { count: batch.items.length, time: formatDate(batch.createdAt) }) }}
                </p>
              </div>
              <div class="flex items-center gap-2">
                <button
                  type="button"
                  class="btn btn-primary btn-sm"
                  :disabled="loading || batchRefreshing || batchAuthId === batch.id || (activeTab === 'kyon888' && !kyon888ConfigConfigured)"
                  @click="startBatchAuth(batch)"
                >
                  <Icon name="play" size="sm" :class="batchAuthId === batch.id ? 'animate-spin' : ''" />
                  <span class="ml-1">{{ t('admin.emails.batchReauthorize') }}</span>
                </button>
                <button
                  type="button"
                  class="btn btn-secondary btn-sm"
                  :disabled="loading || batchRefreshing || clearingBatchId === batch.id"
                  @click="askClearBatch(batch)"
                >
                  <Icon name="trash" size="sm" :class="clearingBatchId === batch.id ? 'animate-spin' : ''" />
                  <span class="ml-1">{{ t('admin.emails.clearBatch') }}</span>
                </button>
              </div>
            </div>

            <div class="email-table-scroll min-w-0 w-full overflow-x-auto">
              <table
                class="email-table text-sm"
                :style="{ minWidth: activeTab === '2fa' ? '2100px' : '1480px' }"
              >
                <thead class="bg-gray-50 dark:bg-dark-800">
                  <tr class="border-b border-gray-200 text-left text-xs font-medium tracking-wide text-gray-500 dark:border-dark-600 dark:text-gray-400">
                    <th class="whitespace-nowrap px-4 py-2">#</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ primaryHeader }}</th>
                    <th v-if="isCodeTab" class="whitespace-nowrap px-4 py-2">{{ t('common.email') }}</th>
                    <th v-if="activeTab === 'kyon888'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.phone') }}</th>
                    <th v-if="activeTab === 'kyon888'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.chatgptAccountId') }}</th>
                    <th v-if="activeTab !== 'kyon888'" class="whitespace-nowrap px-4 py-2">{{ secondaryHeader }}</th>
                    <th v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.totpSecret') }}</th>
                    <th v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.totpRunStatus') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.status') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.authStatus') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.json') }}</th>
                    <th class="whitespace-nowrap px-4 py-2">{{ t('admin.emails.createdAt') }}</th>
                    <th class="email-actions whitespace-nowrap bg-gray-50 px-4 py-2 text-right dark:bg-dark-800">{{ t('common.actions') }}</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(row, index) in batch.items" :key="recordKey(row, index)" class="border-b border-gray-100 last:border-0 dark:border-dark-700">
                    <td class="whitespace-nowrap px-4 py-3 text-gray-500 dark:text-gray-400">{{ index + 1 }}</td>
                    <td class="whitespace-nowrap px-4 py-3 font-mono text-gray-900 dark:text-gray-100" :title="primaryValue(row)">
                      {{ primaryValue(row) || '-' }}
                    </td>
                    <td
                      v-if="isCodeTab"
                      class="whitespace-nowrap px-4 py-3 font-mono text-gray-900 dark:text-gray-100"
                      :title="acEmailValue(row)"
                    >
                      {{ acEmailValue(row) || '-' }}
                    </td>
                    <td v-if="activeTab === 'kyon888'" class="whitespace-nowrap px-4 py-3 font-mono text-xs text-gray-600 dark:text-gray-300" :title="String(row.phone || '')">
                      {{ row.phone || '-' }}
                    </td>
                    <td v-if="activeTab === 'kyon888'" class="whitespace-nowrap px-4 py-3 font-mono text-xs text-gray-600 dark:text-gray-300" :title="String(row.chatgpt_account_id || '')">
                      {{ row.chatgpt_account_id || '-' }}
                    </td>
                    <td v-if="activeTab !== 'kyon888'" class="whitespace-nowrap px-4 py-3 font-mono text-xs text-gray-600 dark:text-gray-300" :title="secondaryValue(row)">
                      {{ secondaryValue(row) || '-' }}
                    </td>
                    <td v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-3 align-top">
                      <div class="font-mono text-sm text-gray-900 dark:text-gray-100" :title="String(row.totp_secret || '')">
                        {{ row.totp_secret || '-' }}
                      </div>
                    </td>
                    <td v-if="activeTab === '2fa'" class="whitespace-nowrap px-4 py-3 align-top">
                      <span :class="totpRunClass(row)" class="rounded-full px-2 py-0.5 text-xs font-medium">
                        {{ totpRunLabel(row) }}
                      </span>
                      <div v-if="row.totp_plan" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ String(row.totp_plan).toUpperCase() }}</div>
                      <div v-if="row.totp_changed_at" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ formatDate(row.totp_changed_at) }}</div>
                      <div v-if="row.totp_error" class="mt-1 text-xs text-red-500" :title="String(row.totp_error)">{{ row.totp_error }}</div>
                      <div
                        v-if="row.totp_secret && (row.totp_run_status === 'success' || row.totp_changed_at)"
                        class="mt-1 font-mono text-[11px] text-gray-600 dark:text-gray-300"
                        :title="String(row.totp_secret)"
                      >
                        {{ t('admin.emails.totpChangedSecret') }}: {{ row.totp_secret }}
                      </div>
                      <button
                        type="button"
                        class="mt-2 block text-xs text-primary-600 hover:underline dark:text-primary-400"
                        @click="viewChange2FALog(row)"
                      >
                        {{ t('admin.emails.viewChange2FALog') }}
                      </button>
                      <button
                        v-if="isChange2FARunning(row)"
                        type="button"
                        class="mt-1 block text-xs text-red-600 hover:underline disabled:opacity-60 dark:text-red-400"
                        :disabled="isChange2FAInterrupting(row.id)"
                        @click="interruptChange2FA(row)"
                      >
                        {{ isChange2FAInterrupting(row.id) ? t('admin.emails.change2FAInterrupting') : t('admin.emails.change2FAInterrupt') }}
                      </button>
                    </td>
                    <td class="whitespace-nowrap px-4 py-3 align-top">
                      <span :class="statusClass(row)" class="rounded-full px-2 py-0.5 text-xs font-medium">
                        {{ statusLabel(row) }}
                      </span>
                      <div v-if="row.error" class="mt-1 text-xs text-red-500" :title="String(row.error)">{{ row.error }}</div>
                    </td>
                    <td class="whitespace-nowrap px-4 py-3 align-top">
                      <span
                        :class="[
                          'rounded-full px-2 py-0.5 text-xs font-medium',
                          row.auth_status === 'authorized'
                            ? 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-400'
                            : row.auth_status === 'failed'
                              ? 'bg-red-100 text-red-700 dark:bg-red-500/20 dark:text-red-400'
                              : 'bg-gray-100 text-gray-700 dark:bg-dark-600 dark:text-gray-400'
                        ]"
                      >
                        {{ row.auth_status === 'authorized' ? t('admin.emails.authAuthorized') : row.auth_status === 'failed' ? t('admin.emails.authFailed') : t('admin.emails.authPending') }}
                      </span>
                      <div v-if="row.auth_error" class="mt-1 text-xs text-red-500" :title="String(row.auth_error)">{{ row.auth_error }}</div>
                    </td>
                    <td class="whitespace-nowrap px-4 py-3">
                      <button type="button" class="text-xs text-primary-600 hover:underline dark:text-primary-400" @click="openDetails(row)">
                        {{ t('admin.emails.viewJson') }}
                      </button>
                    </td>
                    <td class="whitespace-nowrap px-4 py-3 text-xs text-gray-500 dark:text-gray-400">{{ formatDate(row.created_at) }}</td>
                    <td class="email-actions whitespace-nowrap bg-white px-4 py-3 dark:bg-dark-800">
                      <div class="flex items-center justify-end gap-1 whitespace-nowrap">
                        <button
                          v-if="activeTab === '2fa'"
                          type="button"
                          class="btn btn-secondary btn-sm"
                          :disabled="batchRefreshing || clearingBatchId !== null || rowAuthId === row.id || !row.totp_secret"
                          :title="t('admin.emails.change2FA')"
                          @click="startChange2FA(row)"
                        >
                          <Icon name="key" size="sm" :class="isChange2FARunning(row) ? 'animate-spin' : ''" />
                          <span class="ml-1">{{ t('admin.emails.change2FA') }}</span>
                        </button>
                        <button
                          v-if="activeTab === '2fa' && isChange2FARunning(row)"
                          type="button"
                          class="btn btn-secondary btn-sm text-red-700 dark:text-red-300"
                          :disabled="batchRefreshing || clearingBatchId !== null || isChange2FAInterrupting(row.id)"
                          :title="t('admin.emails.change2FAInterrupt')"
                          @click="interruptChange2FA(row)"
                        >
                          <span>{{ isChange2FAInterrupting(row.id) ? t('admin.emails.change2FAInterrupting') : t('admin.emails.change2FAInterrupt') }}</span>
                        </button>
                        <button
                          type="button"
                          class="btn btn-secondary btn-sm"
                          :disabled="batchRefreshing || clearingBatchId !== null || rowAuthId === row.id || isChange2FARunning(row) || (row.type === 'kyon888' && !kyon888ConfigConfigured)"
                          :title="t('admin.emails.reauthorize')"
                          @click="startSingleAuth(row)"
                        >
                          <Icon name="refresh" size="sm" :class="rowAuthId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1">{{ t('admin.emails.reauthorize') }}</span>
                        </button>
                        <button v-if="isCodeTab" type="button" class="btn btn-secondary btn-sm" :disabled="batchRefreshing || clearingBatchId !== null || refreshingId === row.id" :title="t('admin.emails.refreshAc')" @click="refreshAc(row)">
                          <Icon name="refresh" size="sm" :class="refreshingId === row.id ? 'animate-spin' : ''" />
                          <span class="ml-1">{{ t('admin.emails.refreshAc') }}</span>
                        </button>
                        <button type="button" class="btn btn-secondary btn-sm" :disabled="batchRefreshing || clearingBatchId !== null" :title="t('common.delete')" @click="askDelete(row)">
                          <Icon name="trash" size="sm" />
                          <span class="ml-1">{{ t('common.delete') }}</span>
                        </button>
                      </div>
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>
          </section>
        </div>
      </div>
    </div>

    <BaseDialog :show="showDetails" :title="t('admin.emails.detailTitle')" width="extra-wide" @close="showDetails = false">
      <pre class="max-h-[65vh] overflow-auto whitespace-pre-wrap break-words rounded-lg bg-gray-50 p-4 text-xs text-gray-800 dark:bg-dark-900 dark:text-gray-200">{{ selectedJson }}</pre>
    </BaseDialog>

    <ConfirmDialog
      :show="confirmMode !== null"
      :title="confirmTitle"
      :message="confirmMessage"
      :danger="true"
      :confirm-text="t('common.confirm')"
      @confirm="confirmAction"
      @cancel="closeConfirm"
    />

    <!-- Batch Reauthorize Modal -->
    <BaseDialog
      :show="showBatchAuth"
      :title="t('admin.emails.batchReauthorizeTitle')"
      width="normal"
      @close="closeBatchAuth"
    >
      <div class="space-y-4">
        <p class="text-sm text-gray-600 dark:text-gray-400">
          {{ activeTab === 'kyon888' ? t('admin.emails.kyon888BatchReauthorizeDesc') : t('admin.emails.batchReauthorizeDesc') }}
        </p>
        
        <!-- Concurrency setting -->
        <div v-if="batchAuthStatus === 'idle'" class="flex items-center gap-3">
          <label class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.emails.batchReauthorizeConcurrency') }}</label>
          <input v-model.number="batchConcurrency" type="number" min="1" max="10" class="input w-20 text-sm" />
        </div>

        <!-- Realtime log terminal -->
        <div v-if="batchAuthStatus !== 'idle'" class="group relative">
          <div
            ref="batchTerminalRef"
            class="max-h-[300px] min-h-[160px] overflow-y-auto rounded-xl border border-gray-700 bg-gray-900 p-4 font-mono text-sm dark:border-dark-800 dark:bg-black"
          >
            <div v-for="(line, index) in batchAuthLines" :key="index" :class="line.class">
              <span v-if="line.time" class="mr-1 text-gray-600">{{ line.time }}</span>{{ line.text }}
            </div>
            <div v-if="batchAuthStatus === 'connecting'" class="mt-2 flex items-center gap-2 text-gray-400">
              <Icon name="refresh" size="sm" class="animate-spin" :stroke-width="2" />
              <span>{{ t('admin.emails.batchReauthorizeRunning') }}</span>
            </div>
            <div v-if="batchAuthStatus === 'success'" class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-green-400">
              <Icon name="check" size="sm" :stroke-width="2" />
              <span>{{ t('admin.emails.batchReauthorizeComplete') }}</span>
            </div>
            <div v-else-if="batchAuthStatus === 'error'" class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-red-400">
              <Icon name="x" size="sm" :stroke-width="2" />
              <span>{{ batchAuthError }}</span>
            </div>
          </div>
        </div>
      </div>

      <template #footer>
        <div class="flex justify-end gap-3">
          <button @click="closeBatchAuth" class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500">
            {{ batchAuthStatus === 'idle' ? t('common.cancel') : t('common.close') }}
          </button>
          <button
            v-if="batchAuthStatus === 'idle'"
            @click="runBatchAuth"
            :disabled="batchAuthEmailIds.length === 0"
            class="flex items-center gap-2 rounded-lg bg-primary-500 px-4 py-2 text-sm font-medium text-white transition-all hover:bg-primary-600 disabled:cursor-not-allowed disabled:bg-primary-400"
          >
            <Icon name="play" size="sm" :stroke-width="2" />
            <span>{{ t('admin.emails.batchReauthorizeStart') }} ({{ batchAuthEmailIds.length }})</span>
          </button>
        </div>
      </template>
    </BaseDialog>

    <!-- Single Reauthorize Modal -->
    <BaseDialog
      :show="showSingleAuth"
      :title="t('admin.emails.singleReauthorizeTitle')"
      width="normal"
      @close="closeSingleAuth"
    >
      <div class="space-y-4">
        <p class="text-sm text-gray-600 dark:text-gray-400">
          {{ singleAuthType === 'kyon888' ? t('admin.emails.kyon888SingleReauthorizeDesc') : t('admin.emails.singleReauthorizeDesc') }}
          <span v-if="singleAuthEmail" class="font-mono text-xs">{{ singleAuthEmail }}</span>
        </p>

        <!-- Realtime log terminal -->
        <div class="group relative">
          <div
            ref="singleTerminalRef"
            class="max-h-[300px] min-h-[160px] overflow-y-auto rounded-xl border border-gray-700 bg-gray-900 p-4 font-mono text-sm dark:border-dark-800 dark:bg-black"
          >
            <div v-for="(line, index) in singleAuthLines" :key="index" :class="line.class">
              <span v-if="line.time" class="mr-1 text-gray-600">{{ line.time }}</span>{{ line.text }}
            </div>
            <div v-if="singleAuthStatus === 'success'" class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-green-400">
              <Icon name="check" size="sm" :stroke-width="2" />
              <span>{{ t('admin.emails.batchReauthorizeComplete') }}</span>
            </div>
            <div v-else-if="singleAuthStatus === 'error'" class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-red-400">
              <Icon name="x" size="sm" :stroke-width="2" />
              <span>{{ singleAuthError }}</span>
            </div>
          </div>
        </div>
      </div>

      <template #footer>
        <div class="flex justify-end">
          <button @click="closeSingleAuth" class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500">
            {{ t('common.close') }}
          </button>
        </div>
      </template>
    </BaseDialog>

    <!-- Change 2FA Modal -->
    <BaseDialog
      :show="showChange2FA"
      :title="t('admin.emails.change2FATitle')"
      width="wide"
      @close="closeChange2FA"
    >
      <div class="space-y-4">
        <p class="text-sm text-gray-600 dark:text-gray-400">
          {{ t('admin.emails.change2FADesc') }}
          <span v-if="change2FAEmail" class="ml-1 font-mono text-xs">{{ change2FAEmail }}</span>
        </p>
        <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.emails.change2FABackgroundHint') }}</p>
        <label class="block space-y-1.5">
          <span class="text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.emails.change2FAProxy') }}</span>
          <select
            v-model="change2FAProxyId"
            :disabled="change2FAStatus === 'connecting'"
            class="w-full rounded-lg border border-gray-300 bg-white px-3 py-2 text-sm text-gray-900 focus:border-primary-400 focus:outline-none dark:border-dark-500 dark:bg-dark-700 dark:text-gray-200"
          >
            <option :value="0">{{ t('admin.emails.change2FAProxyRandom') }}</option>
            <option :value="-1">{{ t('admin.emails.change2FAProxyNone') }}</option>
            <option v-for="p in change2FAProxyList" :key="p.id" :value="p.id">
              {{ p.name || p.host }} ({{ p.protocol }}://{{ p.host }}:{{ p.port }})
            </option>
          </select>
          <span class="block text-xs text-gray-400 dark:text-gray-500">{{ t('admin.emails.change2FAProxyHint') }}</span>
        </label>
        <div v-if="change2FASecret" class="rounded-lg bg-gray-50 px-3 py-2 font-mono text-xs text-gray-700 dark:bg-dark-800 dark:text-gray-200">
          {{ t('admin.emails.totpSecret') }}: {{ change2FASecret }}
        </div>
        <div class="group relative">
          <div
            ref="change2FATerminalRef"
            class="max-h-[300px] min-h-[160px] overflow-y-auto rounded-xl border border-gray-700 bg-gray-900 p-4 font-mono text-sm dark:border-dark-800 dark:bg-black"
          >
            <div v-for="(line, index) in change2FALines" :key="index" :class="line.class">
              <span v-if="line.time" class="mr-1 text-gray-600">{{ line.time }}</span>{{ line.text }}
            </div>
            <div v-if="change2FAStatus === 'connecting'" class="mt-2 flex items-center gap-2 text-gray-400">
              <Icon name="refresh" size="sm" class="animate-spin" :stroke-width="2" />
              <span>{{ t('admin.emails.change2FARunning') }}</span>
            </div>
            <div v-if="change2FAStatus === 'success'" class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-green-400">
              <Icon name="check" size="sm" :stroke-width="2" />
              <span>{{ t('admin.emails.change2FAComplete') }}</span>
            </div>
            <div v-else-if="change2FAStatus === 'error'" class="mt-3 flex items-center gap-2 border-t border-gray-700 pt-3 text-red-400">
              <Icon name="x" size="sm" :stroke-width="2" />
              <span>{{ change2FAError || t('admin.emails.change2FAFailed') }}</span>
            </div>
          </div>
        </div>
      </div>

      <template #footer>
        <div class="flex justify-end gap-2">
          <button
            v-if="change2FAStatus === 'connecting'"
            type="button"
            class="rounded-lg bg-red-50 px-4 py-2 text-sm font-medium text-red-700 transition-colors hover:bg-red-100 disabled:opacity-60 dark:bg-red-500/10 dark:text-red-300 dark:hover:bg-red-500/20"
            :disabled="change2FAInterrupting"
            @click="interruptChange2FA()"
          >
            {{ change2FAInterrupting ? t('admin.emails.change2FAInterrupting') : t('admin.emails.change2FAInterrupt') }}
          </button>
          <button @click="closeChange2FA" class="rounded-lg bg-gray-100 px-4 py-2 text-sm font-medium text-gray-700 transition-colors hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-300 dark:hover:bg-dark-500">
            {{ change2FAStatus === 'connecting' ? t('admin.emails.change2FARunInBackground') : t('common.close') }}
          </button>
        </div>
      </template>
    </BaseDialog>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import { Icon } from '@/components/icons'
import { adminAPI, type EmailBatch, type EmailMailboxType, type EmailRecord, type Kyon888CDKQuota } from '@/api/admin'
import type { Proxy } from '@/types'
import { useAppStore } from '@/stores/app'
import EmailPickupConfig from '@/components/admin/email/EmailPickupConfig.vue'

const { t, locale } = useI18n()
const appStore = useAppStore()

type TabKey = EmailMailboxType | 'pickup'

const activeTab = ref<TabKey>('microsoft')
const items = ref<EmailRecord[]>([])
const batches = ref<EmailBatch[]>([])
const total = ref(0)
const counts = ref<Record<TabKey, number>>({ '2fa': 0, microsoft: 0, icloud: 0, ac: 0, camodel: 0, kyon888: 0, pickup: 0 })
const loading = ref(false)
const importing = ref(false)
const refreshingId = ref<number | string | null>(null)
const batchRefreshing = ref(false)
const importText = ref('')
const batchName = ref('')
const kyon888ConfigCDK = ref('')
const kyon888ConfigCountry = ref('JP')
const kyon888ConfigConfigured = ref(false)
const kyon888ConfigLoading = ref(false)
const kyon888ConfigSaving = ref(false)
const kyon888Quota = ref<Kyon888CDKQuota | null>(null)
const kyon888QuotaLoading = ref(false)
const kyon888QuotaError = ref('')
const lastImported = ref<number | null>(null)
const errorMessage = ref('')
const fileInput = ref<HTMLInputElement | null>(null)
const selected = ref<EmailRecord | null>(null)
const showDetails = ref(false)
const confirmMode = ref<'delete' | 'clear' | 'clearAll' | 'clearBatch' | null>(null)
const pendingDelete = ref<EmailRecord | null>(null)
const pendingBatch = ref<EmailBatchGroup | null>(null)
const pendingBatchType = ref<EmailMailboxType | undefined>(undefined)
const pendingClearType = ref<EmailMailboxType | undefined>(undefined)
const clearingBatchId = ref<string | null>(null)

// Batch reauthorize state
const showBatchAuth = ref(false)
const batchAuthStatus = ref<'idle' | 'connecting' | 'success' | 'error'>('idle')
const batchAuthLines = ref<Array<{ text: string; time: string; class: string }>>([])
const batchAuthError = ref('')
const batchAuthEmailIds = ref<number[]>([])
const batchAuthId = ref<string | null>(null) // batch_id currently being authorized
const batchConcurrency = ref(3)
const batchTerminalRef = ref<HTMLElement | null>(null)
let batchAbortController: AbortController | null = null

// Single reauthorize state
const showSingleAuth = ref(false)
const singleAuthStatus = ref<'idle' | 'connecting' | 'success' | 'error'>('idle')
const singleAuthLines = ref<Array<{ text: string; time: string; class: string }>>([])
const singleAuthError = ref('')
const singleAuthEmail = ref('')
const singleAuthType = ref<EmailMailboxType | string>('')
const rowAuthId = ref<number | string | null>(null) // email record id being authorized
const singleTerminalRef = ref<HTMLElement | null>(null)
let singleAbortController: AbortController | null = null

const showChange2FA = ref(false)
type Change2FALine = { text: string; time: string; class: string }
type Change2FAView = {
  id: string
  email: string
  secret: string
  status: 'idle' | 'connecting' | 'success' | 'error'
  error: string
  lines: Change2FALine[]
}
const change2FAViewId = ref<string | null>(null)
const change2FAViews = ref<Record<string, Change2FAView>>({})
const change2FAFollowers = new Set<string>()
const change2FAControllers = new Map<string, AbortController>()
let change2FAPollTimer: number | null = null
const change2FATerminalRef = ref<HTMLElement | null>(null)
const change2FAProxyId = ref(0)
const change2FAProxyList = ref<Proxy[]>([])
const change2FAInterruptingIds = ref<Record<string, boolean>>({})
let kyon888QuotaTimer: number | null = null

const change2FAView = computed(() => (
  change2FAViewId.value ? change2FAViews.value[change2FAViewId.value] || null : null
))
const change2FAStatus = computed(() => change2FAView.value?.status || 'idle')
const change2FALines = computed(() => change2FAView.value?.lines || [])
const change2FAError = computed(() => change2FAView.value?.error || '')
const change2FAEmail = computed(() => change2FAView.value?.email || '')
const change2FASecret = computed(() => change2FAView.value?.secret || '')

const KYON888_QUOTA_POLL_MS = 10_000

interface EmailBatchGroup {
  id: string
  name: string
  createdAt: string | null
  items: EmailRecord[]
}

const tabEntries = computed(() => [
  { key: 'microsoft' as const, label: t('admin.emails.microsoft') },
  { key: '2fa' as const, label: t('admin.emails.twofa') },
  { key: 'icloud' as const, label: t('admin.emails.icloud') },
  { key: 'ac' as const, label: t('admin.emails.ac') },
  { key: 'camodel' as const, label: t('admin.emails.camodel') },
  { key: 'kyon888' as const, label: t('admin.emails.kyon888') },
  { key: 'pickup' as const, label: t('admin.emails.pickupConfigTab') }
])
const isCodeTab = computed(() => activeTab.value === 'ac' || activeTab.value === 'camodel')
const activeTabLabel = computed(() => tabEntries.value.find((entry) => entry.key === activeTab.value)?.label || activeTab.value)
const importHint = computed(() => t(`admin.emails.hints.${activeTab.value}`))
const importPlaceholder = computed(() => t(`admin.emails.placeholders.${activeTab.value}`))
const primaryHeader = computed(() => isCodeTab.value ? t('admin.emails.code') : t('common.email'))
const secondaryHeader = computed(() => {
  if (activeTab.value === 'microsoft' || activeTab.value === 'camodel') return t('admin.emails.microsoftFields')
  if (activeTab.value === '2fa') return t('admin.emails.twofaFields')
  if (activeTab.value === 'icloud') return t('admin.emails.pickupAddress')
  if (activeTab.value === 'kyon888') return t('admin.emails.kyon888Fields')
  return t('admin.emails.resultToken')
})

const confirmTitle = computed(() => {
  if (confirmMode.value === 'delete') return t('admin.emails.deleteTitle')
  if (confirmMode.value === 'clearBatch') return t('admin.emails.clearBatchTitle')
  return t('admin.emails.clearTitle')
})
const confirmMessage = computed(() => confirmMode.value === 'clear'
  ? t('admin.emails.clearConfirm', { type: activeTabLabel.value })
  : confirmMode.value === 'clearAll'
    ? t('admin.emails.clearAllConfirm')
    : confirmMode.value === 'clearBatch'
      ? t('admin.emails.clearBatchConfirm', {
        name: pendingBatch.value ? batchTitle(pendingBatch.value) : '',
        count: pendingBatch.value?.items.length ?? 0
      })
      : t('admin.emails.deleteConfirm', { value: primaryValue(pendingDelete.value) || '' }))

const totalRecordCount = computed(() => Object.values(counts.value).reduce((sum, count) => sum + (Number.isFinite(count) ? count : 0), 0))
const kyon888QuotaUsagePercent = computed(() => {
  const quota = Number(kyon888Quota.value?.quota || 0)
  const used = Number(kyon888Quota.value?.used || 0)
  if (!Number.isFinite(quota) || quota <= 0 || !Number.isFinite(used) || used <= 0) return 0
  return Math.min(100, Math.max(0, (used / quota) * 100))
})

function normalizeRows(value: unknown): EmailRecord[] {
  if (!Array.isArray(value)) return []
  return value.filter((row): row is EmailRecord => !!row && typeof row === 'object')
}

function normalizeBatches(value: unknown): EmailBatch[] {
  if (!Array.isArray(value)) return []
  return value.filter((batch): batch is EmailBatch => {
    return !!batch && typeof batch === 'object' && typeof (batch as Record<string, unknown>).batch_id === 'string'
  })
}

function rowBatchId(row: EmailRecord): string {
  const value = row.batch_id == null ? '' : String(row.batch_id).trim()
  return value || `legacy-${activeTab.value}`
}

const groupedBatches = computed<EmailBatchGroup[]>(() => {
  const groups = new Map<string, EmailBatchGroup>()
  for (const batch of batches.value) {
    const id = String(batch.batch_id || '').trim()
    if (!id) continue
    groups.set(id, {
      id,
      name: String(batch.batch_name || '').trim(),
      createdAt: batch.batch_created_at ? String(batch.batch_created_at) : null,
      items: []
    })
  }

  for (const row of items.value) {
    const id = rowBatchId(row)
    let group = groups.get(id)
    if (!group) {
      group = {
        id,
        name: String(row.batch_name || '').trim(),
        createdAt: row.batch_created_at ? String(row.batch_created_at) : null,
        items: []
      }
      groups.set(id, group)
    }
    if (!group.name && row.batch_name) group.name = String(row.batch_name).trim()
    if (!group.createdAt && row.batch_created_at) group.createdAt = String(row.batch_created_at)
    group.items.push(row)
  }

  return [...groups.values()]
    .filter((group) => group.items.length > 0)
    .map((group) => ({
      ...group,
      createdAt: group.createdAt || group.items[0]?.created_at || null
    }))
})

function batchTitle(batch: Pick<EmailBatchGroup, 'name' | 'id'>): string {
  return batch.name || t('admin.emails.batchDefault', { id: batch.id })
}

async function load(opts?: { silent?: boolean }) {
  const type = activeTab.value
  if (type === 'pickup') {
    if (!opts?.silent) loading.value = false
    items.value = []
    batches.value = []
    total.value = 0
    return
  }
  if (!opts?.silent) loading.value = true
  errorMessage.value = ''
  try {
    const result = await adminAPI.emails.list(type)
    items.value = normalizeRows(result?.items)
    batches.value = normalizeBatches(result?.batches)
    total.value = Number.isFinite(result?.total) ? Number(result.total) : items.value.length
    counts.value[type] = total.value
    syncChange2FAPoll()
  } catch (error) {
    if (!opts?.silent) {
      items.value = []
      batches.value = []
      total.value = 0
      errorMessage.value = error instanceof Error ? error.message : String(error || t('common.unknownError'))
      appStore.showError(errorMessage.value)
    }
  } finally {
    if (!opts?.silent) loading.value = false
  }
}

async function loadKyon888Config() {
  kyon888ConfigLoading.value = true
  try {
    const config = await adminAPI.emails.getKyon888Config()
    kyon888ConfigConfigured.value = Boolean(config?.cdk_configured)
    kyon888ConfigCountry.value = String(config?.country || 'JP').toUpperCase()
    // The backend never returns the CDK. An empty field means "keep the
    // existing value" when saving.
    kyon888ConfigCDK.value = ''
    if (kyon888ConfigConfigured.value) {
      void refreshKyon888Quota(true)
    } else {
      kyon888Quota.value = null
      kyon888QuotaError.value = ''
    }
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : String(error || t('common.unknownError')))
  } finally {
    kyon888ConfigLoading.value = false
  }
}

async function refreshKyon888Quota(silent = true) {
  if (kyon888QuotaLoading.value) return
  if (!kyon888ConfigConfigured.value) {
    kyon888Quota.value = null
    kyon888QuotaError.value = ''
    return
  }
  kyon888QuotaLoading.value = true
  if (!silent) kyon888QuotaError.value = ''
  try {
    const quota = await adminAPI.emails.checkKyon888CDK()
    kyon888Quota.value = quota
    kyon888ConfigConfigured.value = Boolean(quota?.cdk_configured)
    kyon888QuotaError.value = quota?.error || (quota?.ok === false ? t('admin.emails.kyon888QuotaCheckFailed') : '')
  } catch (error) {
    kyon888QuotaError.value = error instanceof Error ? error.message : String(error || t('common.unknownError'))
    if (!silent) appStore.showError(kyon888QuotaError.value)
  } finally {
    kyon888QuotaLoading.value = false
  }
}

async function saveKyon888Config() {
  if (kyon888ConfigSaving.value) return
  kyon888ConfigSaving.value = true
  try {
    const config = await adminAPI.emails.updateKyon888Config({
      cdk: kyon888ConfigCDK.value.trim() || undefined,
      country: kyon888ConfigCountry.value.trim().toUpperCase()
    })
    kyon888ConfigConfigured.value = Boolean(config?.cdk_configured)
    kyon888ConfigCountry.value = String(config?.country || 'JP').toUpperCase()
    kyon888ConfigCDK.value = ''
    await refreshKyon888Quota(false)
    appStore.showSuccess(t('admin.emails.kyon888ConfigSaved'))
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : String(error || t('common.unknownError')))
  } finally {
    kyon888ConfigSaving.value = false
  }
}

function startKyon888QuotaPolling() {
  stopKyon888QuotaPolling()
  if (activeTab.value !== 'kyon888') return
  kyon888QuotaTimer = window.setInterval(() => {
    void refreshKyon888Quota(true)
  }, KYON888_QUOTA_POLL_MS)
}

function stopKyon888QuotaPolling() {
  if (kyon888QuotaTimer !== null) {
    window.clearInterval(kyon888QuotaTimer)
    kyon888QuotaTimer = null
  }
}

async function loadCounts() {
  await Promise.all(tabEntries.value.map(async ({ key }) => {
    if (key === 'pickup') {
      counts.value[key] = 0
      return
    }
    try {
      const result = await adminAPI.emails.list(key)
      counts.value[key] = Number.isFinite(result?.total) ? Number(result.total) : normalizeRows(result?.items).length
    } catch {
      // A count request must never prevent the active tab from rendering.
      counts.value[key] = counts.value[key] ?? 0
    }
  }))
}

async function doImport() {
  const type = activeTab.value
  if (type === 'pickup') return
  const content = importText.value.trim()
  if (!content) return
  importing.value = true
  try {
    const result = await adminAPI.emails.importEmails(type, content, batchName.value)
    const imported = typeof result?.imported === 'number' ? result.imported : content.split(/\r?\n/).filter(Boolean).length
    lastImported.value = imported
    importText.value = ''
    batchName.value = ''
    if (fileInput.value) fileInput.value.value = ''
    appStore.showSuccess(t('admin.emails.importSuccess', { count: imported }))
    await Promise.all([load(), loadCounts()])
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : String(error || t('common.unknownError')))
  } finally {
    importing.value = false
  }
}

async function onFileChange(event: Event) {
  const input = event.target as HTMLInputElement | null
  const file = input?.files?.[0]
  if (!file) return
  try {
    importText.value = await file.text()
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : t('common.fileReadFailed'))
  } finally {
    if (input) input.value = ''
  }
}

function primaryValue(row: EmailRecord | null | undefined): string {
  if (!row) return ''
  if (isCodeTab.value || row.type === 'ac' || row.type === 'camodel') return String(row.code ?? row.email ?? '')
  return String(row.email ?? '')
}

function secondaryValue(row: EmailRecord): string {
  if (activeTab.value === 'microsoft' || activeTab.value === 'camodel') {
    const values = [row.password, row.client_id, row.token].map((value) => value == null ? '' : String(value))
    return values.filter(Boolean).join(' · ')
  }
  if (activeTab.value === '2fa') {
    const values = [row.password, row.totp_secret].map((value) => value == null ? '' : String(value))
    return values.filter(Boolean).join(' · ')
  }
  if (activeTab.value === 'icloud') return String(row.pickup_address ?? '')
  const account = row.account
  const accountEmail = account && typeof account === 'object' && 'email' in account
    ? String((account as { email?: unknown }).email ?? '')
    : ''
  return String(row.result_token ?? accountEmail ?? row.email ?? '')
}

/** Resolve the mailbox email returned by the AC redeem endpoint. */
function acEmailValue(row: EmailRecord): string {
  const direct = row.email == null ? '' : String(row.email).trim()
  if (direct) return direct

  const raw = jsonObject(row)
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return ''
  const source = raw as Record<string, unknown>
  const rawEmail = source.email
  if (rawEmail != null && String(rawEmail).trim()) return String(rawEmail).trim()
  for (const section of ['account', 'mailbox']) {
    const value = source[section]
    if (!value || typeof value !== 'object' || Array.isArray(value)) continue
    const email = (value as Record<string, unknown>).email
    if (email != null && String(email).trim()) return String(email).trim()
  }
  return ''
}

function recordKey(row: EmailRecord, index: number): string {
  return String(row.id ?? `${row.type || activeTab.value}-${index}`)
}

function jsonObject(row: EmailRecord | null): unknown {
  if (!row) return {}
  if (row.raw !== undefined && row.raw !== null) {
    if (typeof row.raw === 'string') {
      try { return JSON.parse(row.raw) } catch { return row.raw }
    }
    return row.raw
  }
	return row
}

const selectedJson = computed(() => {
  try { return JSON.stringify(jsonObject(selected.value), null, 2) || '{}' } catch { return String(jsonObject(selected.value)) }
})

async function openDetails(row: EmailRecord) {
  selected.value = row
  showDetails.value = true
  if (row.id === undefined || row.id === null) return
  try { selected.value = await adminAPI.emails.get(row.id) } catch { /* local row is still useful */ }
}

function statusLabel(row: EmailRecord): string {
  if (row.error) return t('admin.emails.failed')
  return row.status ? String(row.status) : t('admin.emails.saved')
}

function statusClass(row: EmailRecord): string {
  return row.error
    ? 'bg-red-100 text-red-700 dark:bg-red-500/20 dark:text-red-300'
    : 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-300'
}

function totpRunInterrupted(row: EmailRecord): boolean {
  const error = String(row.totp_error || '')
  return error.includes('已中断') || error.toLowerCase().includes('interrupt')
}

function totpRunLabel(row: EmailRecord): string {
  const status = String(row.totp_run_status || '').trim()
  if (status === 'running') return t('admin.emails.totpRunRunning')
  if (status === 'success') return t('admin.emails.totpRunSuccess')
  if (status === 'failed' && totpRunInterrupted(row)) return t('admin.emails.totpRunInterrupted')
  if (status === 'failed') return t('admin.emails.totpRunFailed')
  return t('admin.emails.totpRunIdle')
}

function totpRunClass(row: EmailRecord): string {
  const status = String(row.totp_run_status || '').trim()
  if (status === 'running') return 'bg-blue-100 text-blue-700 dark:bg-blue-500/20 dark:text-blue-300'
  if (status === 'success') return 'bg-green-100 text-green-700 dark:bg-green-500/20 dark:text-green-300'
  if (status === 'failed' && totpRunInterrupted(row)) return 'bg-amber-100 text-amber-700 dark:bg-amber-500/20 dark:text-amber-300'
  if (status === 'failed') return 'bg-red-100 text-red-700 dark:bg-red-500/20 dark:text-red-300'
  return 'bg-gray-100 text-gray-700 dark:bg-dark-600 dark:text-gray-400'
}

function formatDate(value: unknown): string {
  if (!value) return '-'
  const date = new Date(String(value))
  if (Number.isNaN(date.getTime())) return String(value)
  try { return new Intl.DateTimeFormat(locale.value, { dateStyle: 'short', timeStyle: 'short' }).format(date) } catch { return String(value) }
}

function askDelete(row: EmailRecord) {
  pendingDelete.value = row
  pendingBatch.value = null
  pendingBatchType.value = undefined
  pendingClearType.value = undefined
  confirmMode.value = 'delete'
}

function askClear() {
  pendingDelete.value = null
  pendingBatch.value = null
  pendingBatchType.value = undefined
  pendingClearType.value = activeTab.value === 'pickup' ? undefined : activeTab.value
  confirmMode.value = 'clear'
}

function askClearAll() {
  pendingDelete.value = null
  pendingBatch.value = null
  pendingBatchType.value = undefined
  pendingClearType.value = undefined
  confirmMode.value = 'clearAll'
}

function askClearBatch(batch: EmailBatchGroup) {
  pendingDelete.value = null
  pendingBatch.value = batch
  pendingBatchType.value = activeTab.value === 'pickup' ? undefined : activeTab.value
  pendingClearType.value = undefined
  confirmMode.value = 'clearBatch'
}

function closeConfirm() {
  confirmMode.value = null
  pendingDelete.value = null
  pendingBatch.value = null
  pendingBatchType.value = undefined
  pendingClearType.value = undefined
}

async function confirmAction() {
  const mode = confirmMode.value
  const row = pendingDelete.value
  const batch = pendingBatch.value
  const type = mode === 'clearBatch'
    ? pendingBatchType.value
    : mode === 'clear' ? pendingClearType.value : undefined
  closeConfirm()
  try {
    if (mode === 'delete' && row?.id !== undefined && row?.id !== null) {
      await adminAPI.emails.remove(row.id)
      appStore.showSuccess(t('common.deleted'))
    } else if (mode === 'clearBatch' && batch?.id) {
      const batchId = batch.id
      clearingBatchId.value = batchId
      await adminAPI.emails.clearBatch(batchId, type)
      appStore.showSuccess(t('admin.emails.clearBatchSuccess'))
    } else if (mode === 'clear') {
      await adminAPI.emails.clear(type)
      appStore.showSuccess(t('admin.emails.clearSuccess'))
    } else if (mode === 'clearAll') {
      await adminAPI.emails.clear()
      appStore.showSuccess(t('admin.emails.clearAllSuccess'))
    } else return
    await Promise.all([load(), loadCounts()])
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : String(error || t('common.unknownError')))
  } finally {
    clearingBatchId.value = null
  }
}

async function refreshAc(row: EmailRecord) {
  if (row.id === undefined || row.id === null) return
  refreshingId.value = row.id
  try {
    const refreshed = await adminAPI.emails.refresh(row.id)
    const index = items.value.findIndex((item) => String(item.id) === String(row.id))
    if (index >= 0 && refreshed) items.value[index] = { ...items.value[index], ...refreshed }
    appStore.showSuccess(t('admin.emails.refreshSuccess'))
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : String(error || t('common.unknownError')))
  } finally {
    refreshingId.value = null
  }
}

async function refreshAllRedeemable() {
  if (batchRefreshing.value || (activeTab.value !== 'ac' && activeTab.value !== 'camodel') || items.value.length === 0) return
  const type: 'ac' | 'camodel' = activeTab.value === 'camodel' ? 'camodel' : 'ac'
  batchRefreshing.value = true
  try {
    const result = await adminAPI.emails.refreshAll(type)
    const refreshed = typeof result?.refreshed === 'number' ? result.refreshed : undefined
    const failed = typeof result?.failed === 'number' ? result.failed : 0
    await Promise.all([load(), loadCounts()])
    if (failed > 0) {
      appStore.showError(t('admin.emails.refreshAllPartial', {
        refreshed: refreshed ?? Math.max(0, items.value.length - failed),
        failed
      }))
    } else {
      appStore.showSuccess(t('admin.emails.refreshAllSuccess', {
        count: refreshed ?? items.value.length
      }))
    }
  } catch (error) {
    appStore.showError(error instanceof Error ? error.message : String(error || t('common.unknownError')))
  } finally {
    batchRefreshing.value = false
  }
}

// Batch reauthorize functions
const batchAddLine = (text: string, level?: string) => {
  const classMap: Record<string, string> = {
    info: 'text-cyan-300', debug: 'text-gray-500', warn: 'text-yellow-300',
    error: 'text-red-400', success: 'text-green-400'
  }
  const time = new Date().toLocaleTimeString()
  batchAuthLines.value.push({ text, time, class: classMap[level || 'info'] || 'text-gray-300' })
  nextTick(() => { if (batchTerminalRef.value) batchTerminalRef.value.scrollTop = batchTerminalRef.value.scrollHeight })
}

const startBatchAuth = (batch: EmailBatchGroup) => {
  showBatchAuth.value = true
  batchAuthStatus.value = 'idle'
  batchAuthLines.value = []
  batchAuthError.value = ''
  batchAuthEmailIds.value = batch.items.map((r) => Number(r.id))
  batchAuthId.value = batch.id
}

const closeBatchAuth = () => {
  if (batchAbortController) { batchAbortController.abort(); batchAbortController = null }
  showBatchAuth.value = false
  batchAuthId.value = null
  load() // refresh data
}

const runBatchAuth = async () => {
  if (batchAuthEmailIds.value.length === 0) return
  batchAuthStatus.value = 'connecting'
  batchAuthLines.value = []
  batchAuthError.value = ''

  batchAbortController = new AbortController()
  try {
    const response = await adminAPI.emails.batchReauthorizeEmails(
      batchAuthEmailIds.value,
      batchConcurrency.value,
      '',
      batchAbortController.signal
    )
    if (!response.ok) throw new Error(`HTTP ${response.status}`)
    const reader = response.body?.getReader()
    if (!reader) throw new Error('No response stream')
    const decoder = new TextDecoder()
    let buffer = ''
    let currentEvent = ''

    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      const events = buffer.split('\n\n')
      buffer = events.pop() || ''
      for (const evt of events) {
        for (const line of evt.split('\n')) {
          if (line.startsWith('event:')) currentEvent = line.slice(6).trim()
          else if (line.startsWith('data:')) {
            const raw = line.slice(5).trim()
            if (currentEvent === 'log') {
              try {
                const log = JSON.parse(raw)
                batchAddLine(log.message, log.level)
              } catch { batchAddLine(raw) }
            } else if (currentEvent === 'result') {
              try {
                const result = JSON.parse(raw)
                batchAuthStatus.value = result.success ? 'success' : 'error'
                if (!result.success && result.message) batchAuthError.value = result.message
                if (result.total !== undefined) {
                  batchAddLine(`完成: 成功 ${result.success_count || 0}, 失败 ${result.fail_count || 0}, 共 ${result.total}`, result.success ? 'success' : 'warn')
                }
              } catch {
                batchAuthStatus.value = 'success'
              }
            }
            currentEvent = ''
          }
        }
      }
    }
    if (batchAuthStatus.value === 'connecting') batchAuthStatus.value = 'success'
  } catch (e) {
    if (e instanceof DOMException && e.name === 'AbortError') return
    batchAuthStatus.value = 'error'
    batchAuthError.value = e instanceof Error ? e.message : String(e)
  }
}

// Single reauthorize functions
const singleAddLine = (text: string, level?: string) => {
  const classMap: Record<string, string> = {
    info: 'text-cyan-300', debug: 'text-gray-500', warn: 'text-yellow-300',
    error: 'text-red-400', success: 'text-green-400'
  }
  const time = new Date().toLocaleTimeString()
  singleAuthLines.value.push({ text, time, class: classMap[level || 'info'] || 'text-gray-300' })
  nextTick(() => { if (singleTerminalRef.value) singleTerminalRef.value.scrollTop = singleTerminalRef.value.scrollHeight })
}

const startSingleAuth = async (row: EmailRecord) => {
  showSingleAuth.value = true
  singleAuthStatus.value = 'connecting'
  singleAuthLines.value = []
  singleAuthError.value = ''
  singleAuthEmail.value = String(row.email || '')
  singleAuthType.value = String(row.type || '')
  rowAuthId.value = row.id
  singleAbortController = new AbortController()

  try {
    const response = await adminAPI.emails.reauthorizeEmail(
      row.id,
      '',
      singleAbortController.signal
    )
    if (!response.ok) throw new Error(`HTTP ${response.status}`)
    const reader = response.body?.getReader()
    if (!reader) throw new Error('No response stream')
    const decoder = new TextDecoder()
    let buffer = ''
    let currentEvent = ''

    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      const events = buffer.split('\n\n')
      buffer = events.pop() || ''
      for (const evt of events) {
        for (const line of evt.split('\n')) {
          if (line.startsWith('event:')) currentEvent = line.slice(6).trim()
          else if (line.startsWith('data:')) {
            const raw = line.slice(5).trim()
            if (currentEvent === 'log') {
              try {
                const log = JSON.parse(raw)
                singleAddLine(log.message, log.level)
              } catch { singleAddLine(raw) }
            } else if (currentEvent === 'result') {
              try {
                const result = JSON.parse(raw)
                singleAuthStatus.value = result.success ? 'success' : 'error'
                if (!result.success && result.message) singleAuthError.value = result.message
              } catch {
                singleAuthStatus.value = 'success'
              }
            }
            currentEvent = ''
          }
        }
      }
    }
    if (singleAuthStatus.value === 'connecting') singleAuthStatus.value = 'success'
  } catch (e) {
    if (e instanceof DOMException && e.name === 'AbortError') return
    singleAuthStatus.value = 'error'
    singleAuthError.value = e instanceof Error ? e.message : String(e)
  }
  // Update auth_status on the row locally
  const target = items.value.find((r) => String(r.id) === String(row.id))
  if (target) {
    target.auth_status = singleAuthStatus.value === 'success' ? 'authorized' : 'failed'
  }
}

const closeSingleAuth = () => {
  if (singleAbortController) { singleAbortController.abort(); singleAbortController = null }
  showSingleAuth.value = false
  rowAuthId.value = null
  load() // refresh data
}

function isChange2FARunning(row: EmailRecord): boolean {
  return String(row.totp_run_status || '') === 'running' || change2FAFollowers.has(String(row.id))
}

function isChange2FAInterrupting(id?: number | string | null): boolean {
  return !!id && !!change2FAInterruptingIds.value[String(id)]
}

const change2FAInterrupting = computed(() => isChange2FAInterrupting(change2FAViewId.value))

function change2FAClassFor(level?: string): string {
  const classMap: Record<string, string> = {
    info: 'text-cyan-300', debug: 'text-gray-500', warn: 'text-yellow-300',
    error: 'text-red-400', success: 'text-green-400'
  }
  return classMap[level || 'info'] || 'text-gray-300'
}

function formatChange2FALogTime(value?: string): string {
  if (!value) return new Date().toLocaleTimeString()
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleTimeString()
}

function ensureChange2FAView(row: EmailRecord): Change2FAView {
  const id = String(row.id)
  const existing = change2FAViews.value[id]
  if (existing) {
    existing.email = String(row.email || existing.email)
    if (row.totp_secret) existing.secret = String(row.totp_secret)
    return existing
  }
  const created: Change2FAView = {
    id,
    email: String(row.email || ''),
    secret: String(row.totp_secret || ''),
    status: 'idle',
    error: '',
    lines: []
  }
  change2FAViews.value = { ...change2FAViews.value, [id]: created }
  return created
}

function patchChange2FAView(id: string, patch: Partial<Change2FAView>) {
  const current = change2FAViews.value[id]
  if (!current) return
  change2FAViews.value = {
    ...change2FAViews.value,
    [id]: {
      ...current,
      ...patch,
      id,
      lines: patch.lines ?? current.lines
    }
  }
}

function change2FAAddLine(id: string, text: string, level?: string, time?: string) {
  const current = change2FAViews.value[id]
  if (!current) return
  current.lines = [
    ...current.lines,
    { text, time: formatChange2FALogTime(time), class: change2FAClassFor(level) }
  ]
  change2FAViews.value = { ...change2FAViews.value, [id]: { ...current } }
  if (change2FAViewId.value === id) {
    nextTick(() => {
      if (change2FATerminalRef.value) change2FATerminalRef.value.scrollTop = change2FATerminalRef.value.scrollHeight
    })
  }
}

function openChange2FAModal(row: EmailRecord) {
  ensureChange2FAView(row)
  change2FAViewId.value = String(row.id)
  showChange2FA.value = true
}

function syncChange2FAPoll() {
  const running = items.value.some((row) => String(row.totp_run_status || '') === 'running')
  if (running && change2FAPollTimer == null) {
    change2FAPollTimer = window.setInterval(() => { void load({ silent: true }) }, 3000)
  }
  if (!running && change2FAPollTimer != null) {
    window.clearInterval(change2FAPollTimer)
    change2FAPollTimer = null
  }
}

function stopChange2FAPoll() {
  if (change2FAPollTimer == null) return
  window.clearInterval(change2FAPollTimer)
  change2FAPollTimer = null
}

function applyChange2FARow(
  row: EmailRecord,
  patch: {
    secret?: string
    status?: string
    error?: string
    accountState?: string
    plan?: string
    changed?: boolean
  }
) {
  const target = items.value.find((item) => String(item.id) === String(row.id))
  if (!target) return
  if (patch.secret) target.totp_secret = patch.secret
  if (patch.status !== undefined) target.totp_run_status = patch.status
  if (patch.error !== undefined) target.totp_error = patch.error
  if (patch.accountState) target.totp_account_state = patch.accountState
  if (patch.plan) target.totp_plan = patch.plan
  if (patch.changed) target.totp_changed_at = new Date().toISOString()
  syncChange2FAPoll()
}

function mapChange2FALogLines(logs?: Array<{ message: string; level?: string; time?: string }>): Change2FALine[] {
  if (!logs?.length) {
    return [{ text: t('admin.emails.change2FANoLog'), time: '', class: 'text-gray-500' }]
  }
  return logs.map((log) => ({
    text: log.message,
    time: formatChange2FALogTime(log.time),
    class: change2FAClassFor(log.level)
  }))
}

async function syncChange2FAFromLog(row: EmailRecord, fallbackError = ''): Promise<boolean> {
  const id = String(row.id)
  try {
    const data = await adminAPI.emails.getChange2FALog(row.id)
    const logs = data.logs || []
    if (data.running) {
      patchChange2FAView(id, {
        secret: data.secret || change2FAViews.value[id]?.secret || '',
        status: 'connecting',
        error: '',
        lines: logs.length ? mapChange2FALogLines(logs) : (change2FAViews.value[id]?.lines || [])
      })
      applyChange2FARow(row, { status: 'running', error: '', secret: data.secret || undefined })
      return true
    }
    const status = data.status === 'success' ? 'success' : data.status === 'failed' ? 'error' : 'idle'
    patchChange2FAView(id, {
      secret: data.secret || change2FAViews.value[id]?.secret || '',
      status,
      error: data.error || (status === 'error' ? fallbackError : ''),
      lines: mapChange2FALogLines(logs)
    })
    if (data.status === 'success' || data.status === 'failed') {
      applyChange2FARow(row, {
        secret: data.secret || undefined,
        status: data.status,
        error: data.error || '',
        changed: data.status === 'success' || Boolean(data.secret)
      })
    }
    return data.status === 'success' || data.status === 'failed'
  } catch {
    return false
  }
}

async function viewChange2FALog(row: EmailRecord) {
  if (row.id === undefined || row.id === null) return
  openChange2FAModal(row)
  const id = String(row.id)
  if (change2FAFollowers.has(id)) return
  if (String(row.totp_run_status || '') === 'running') {
    patchChange2FAView(id, { status: 'connecting', error: '' })
    await followChange2FAStream(row)
    return
  }
  try {
    const attached = await syncChange2FAFromLog(row)
    const latest = items.value.find((item) => String(item.id) === id)
    if ((attached && String(latest?.totp_run_status || row.totp_run_status || '') === 'running') || change2FAViews.value[id]?.status === 'connecting') {
      await followChange2FAStream(row)
    }
  } catch (e) {
    patchChange2FAView(id, {
      status: 'error',
      error: e instanceof Error ? e.message : String(e)
    })
  }
}

function proxyURL(proxy: Proxy): string {
  let url = `${proxy.protocol}://${proxy.host}:${proxy.port}`
  if (proxy.username && proxy.password) {
    url = `${proxy.protocol}://${proxy.username}:${proxy.password}@${proxy.host}:${proxy.port}`
  }
  return url
}

async function loadChange2FAProxies() {
  try {
    const all = await adminAPI.proxies.getAll()
    change2FAProxyList.value = all.filter((item) => item.status === 'active')
  } catch {
    change2FAProxyList.value = []
  }
}

function resolveChange2FAProxy(): string {
  const id = change2FAProxyId.value
  if (id === -1) return '__none__'
  if (id === 0) {
    if (change2FAProxyList.value.length === 0) return '__none__'
    const picked = change2FAProxyList.value[Math.floor(Math.random() * change2FAProxyList.value.length)]
    return proxyURL(picked)
  }
  const selected = change2FAProxyList.value.find((item) => item.id === id)
  return selected ? proxyURL(selected) : '__none__'
}

const startChange2FA = async (row: EmailRecord) => {
  if (row.id === undefined || row.id === null) return
  const id = String(row.id)
  if (isChange2FARunning(row) || change2FAFollowers.has(id)) {
    await viewChange2FALog(row)
    return
  }
  openChange2FAModal(row)
  patchChange2FAView(id, {
    email: String(row.email || ''),
    secret: String(row.totp_secret || ''),
    status: 'connecting',
    error: '',
    lines: []
  })
  applyChange2FARow(row, { status: 'running', error: '' })
  await followChange2FAStream(row)
}

async function followChange2FAStream(row: EmailRecord) {
  const id = String(row.id)
  if (change2FAFollowers.has(id)) return
  change2FAFollowers.add(id)
  const controller = new AbortController()
  change2FAControllers.set(id, controller)
  try {
    const response = await adminAPI.emails.change2FAEmail(row.id, resolveChange2FAProxy(), controller.signal)
    if (!response.ok) {
      let message = `HTTP ${response.status}`
      try {
        const payload = await response.json() as { message?: string; error?: string }
        message = payload?.message || payload?.error || message
      } catch {
        // Keep the HTTP status when the error body is not JSON.
      }
      throw new Error(message)
    }
    const reader = response.body?.getReader()
    if (!reader) throw new Error('No response stream')
    const decoder = new TextDecoder()
    let buffer = ''
    let currentEvent = ''
    patchChange2FAView(id, { lines: [] })

    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      const events = buffer.split('\n\n')
      buffer = events.pop() || ''
      for (const evt of events) {
        for (const line of evt.split('\n')) {
          if (line.startsWith('event:')) currentEvent = line.slice(6).trim()
          else if (line.startsWith('data:')) {
            const raw = line.slice(5).trim()
            if (currentEvent === 'log') {
              try {
                const log = JSON.parse(raw)
                change2FAAddLine(id, log.message, log.level, log.time)
              } catch { change2FAAddLine(id, raw) }
            } else if (currentEvent === 'checkpoint') {
              try {
                const payload = JSON.parse(raw) as { secret?: string }
                const secret = String(payload.secret || '').trim()
                if (secret) {
                  patchChange2FAView(id, { secret })
                  applyChange2FARow(row, { secret, changed: true })
                }
              } catch { change2FAAddLine(id, raw) }
            } else if (currentEvent === 'result') {
              try {
                const result = JSON.parse(raw) as {
                  success?: boolean
                  message?: string
                  secret?: string
                  account_state?: string
                  plan?: string
                }
                const secret = String(result.secret || '').trim()
                if (secret) patchChange2FAView(id, { secret })
                patchChange2FAView(id, {
                  status: result.success ? 'success' : 'error',
                  error: result.success ? '' : (result.message || t('admin.emails.change2FAFailed'))
                })
                applyChange2FARow(row, {
                  secret: secret || undefined,
                  status: result.success ? 'success' : 'failed',
                  error: result.success ? '' : (result.message || t('admin.emails.change2FAFailed')),
                  accountState: result.account_state,
                  plan: result.plan,
                  changed: Boolean(result.success || secret)
                })
              } catch {
                patchChange2FAView(id, { status: 'error', error: t('admin.emails.change2FAFailed') })
                applyChange2FARow(row, { status: 'failed', error: t('admin.emails.change2FAFailed') })
              }
            }
            currentEvent = ''
          }
        }
      }
    }
    if ((change2FAViews.value[id]?.status || 'idle') === 'connecting') {
      const stillRunning = await syncChange2FAFromLog(row)
      if (!stillRunning) {
        patchChange2FAView(id, { status: 'error', error: t('admin.emails.change2FAFailed') })
        applyChange2FARow(row, { status: 'failed', error: t('admin.emails.change2FAFailed') })
      }
    }
  } catch (e) {
    if (e instanceof DOMException && e.name === 'AbortError') return
    const message = e instanceof Error ? e.message : String(e)
    const stillRunning = await syncChange2FAFromLog(row, message)
    if (!stillRunning) {
      patchChange2FAView(id, { status: 'error', error: message })
      applyChange2FARow(row, { status: 'failed', error: message })
    }
  } finally {
    change2FAFollowers.delete(id)
    change2FAControllers.delete(id)
    syncChange2FAPoll()
  }
}

async function interruptChange2FA(target?: EmailRecord) {
  const selected = target && typeof target === 'object' && 'id' in target && !('isTrusted' in target)
    ? target
    : undefined
  const id = selected ? String(selected.id) : change2FAViewId.value
  if (!id || change2FAInterruptingIds.value[id]) return
  const row = selected || items.value.find((item) => String(item.id) === id)
  if (row) ensureChange2FAView(row)
  change2FAInterruptingIds.value = { ...change2FAInterruptingIds.value, [id]: true }
  try {
    await adminAPI.emails.cancelChange2FAEmail(id)
    change2FAAddLine(id, t('admin.emails.change2FAInterrupted'), 'warn')
    if (row) {
      applyChange2FARow(row, { status: 'running', error: t('admin.emails.change2FAInterrupted') })
    }
  } catch (e) {
    const message = e instanceof Error ? e.message : String(e)
    change2FAAddLine(id, message, 'error')
    appStore.showError(message)
  } finally {
    const next = { ...change2FAInterruptingIds.value }
    delete next[id]
    change2FAInterruptingIds.value = next
    if (row) {
      await syncChange2FAFromLog(row, t('admin.emails.change2FAInterrupted'))
    }
    void load({ silent: true })
  }
}

const closeChange2FA = () => {
  const running = change2FAStatus.value === 'connecting' || (
    change2FAViewId.value != null &&
    items.value.some((row) => String(row.id) === change2FAViewId.value && String(row.totp_run_status || '') === 'running')
  )
  showChange2FA.value = false
  change2FAViewId.value = null
  if (running) appStore.showInfo(t('admin.emails.change2FABackgroundHint'))
  void load({ silent: true })
}

watch(activeTab, () => {
  if (activeTab.value === '2fa') {
    void loadChange2FAProxies()
  }
  importText.value = ''
  batchName.value = ''
  lastImported.value = null
  void load()
  if (activeTab.value === 'kyon888') {
    void loadKyon888Config()
    startKyon888QuotaPolling()
  } else {
    stopKyon888QuotaPolling()
  }
})

onMounted(() => {
  void Promise.all([load(), loadCounts(), loadChange2FAProxies()])
  if (activeTab.value === 'kyon888') {
    void loadKyon888Config()
    startKyon888QuotaPolling()
  }
})

onBeforeUnmount(() => {
  stopKyon888QuotaPolling()
  stopChange2FAPoll()
  for (const controller of change2FAControllers.values()) {
    controller.abort()
  }
  change2FAControllers.clear()
  change2FAFollowers.clear()
})
</script>

<style scoped>
.email-table-scroll {
  overflow-x: auto;
  overflow-y: visible;
  width: 100%;
  max-width: 100%;
}
.email-table {
  border-collapse: separate;
  border-spacing: 0;
  table-layout: auto;
  width: max-content;
  min-width: 100%;
}
.email-table th,
.email-table td {
  white-space: nowrap;
  vertical-align: top;
}
.email-table .email-actions {
  position: sticky;
  right: 0;
  z-index: 20;
  min-width: 460px;
  box-shadow: -8px 0 8px -8px rgba(0, 0, 0, 0.18);
}
.email-table td.email-actions > div {
  display: flex;
  flex-wrap: nowrap;
  align-items: center;
  justify-content: flex-end;
  gap: 0.25rem;
}
</style>
