<template>
  <fieldset class="min-w-0 space-y-3">
    <legend class="input-label">{{ t('admin.accounts.cursorKeys.title') }}</legend>
    <p class="input-hint">{{ t('admin.accounts.cursorKeys.hint') }}</p>
    <div v-for="(row, i) in modelValue" :key="i" class="grid items-end gap-2 sm:grid-cols-[minmax(0,1fr)_7rem_6rem_auto]">
      <label class="min-w-0">
        <span class="input-label">Key {{ i + 1 }}</span>
        <input :value="row.key" :type="visible ? 'text' : 'password'" required maxlength="4096"
          class="input font-mono" autocomplete="new-password" placeholder="Cursor API key"
          @input="update(i, { key: ($event.target as HTMLInputElement).value })" />
      </label>
      <label>
        <span class="input-label">{{ t('admin.accounts.cursorKeys.rpm') }}</span>
        <input :value="row.requests_per_minute" type="number" required min="1" max="10000" step="1" class="input"
          @input="update(i, { requests_per_minute: ($event.target as HTMLInputElement).valueAsNumber })" />
      </label>
      <label>
        <span class="input-label">{{ t('admin.accounts.cursorKeys.concurrency') }}</span>
        <input :value="row.max_concurrency" type="number" required min="1" max="1000" step="1" class="input"
          @input="update(i, { max_concurrency: ($event.target as HTMLInputElement).valueAsNumber })" />
      </label>
      <button type="button" class="btn btn-secondary" :disabled="modelValue.length <= 1"
        @click="emit('update:modelValue', modelValue.filter((_, n) => n !== i))">{{ t('common.remove') }}</button>
    </div>
    <div class="flex flex-wrap gap-2">
      <button type="button" class="btn btn-secondary" :disabled="modelValue.length >= 64"
        @click="emit('update:modelValue', [...modelValue, newCursorKey()])">{{ t('admin.accounts.cursorKeys.add') }}</button>
      <button type="button" class="btn btn-secondary" :aria-pressed="visible"
        @click="visible = !visible">{{ t(visible ? 'admin.accounts.cursorKeys.hide' : 'admin.accounts.cursorKeys.reveal') }}</button>
    </div>
  </fieldset>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { newCursorKey, type CursorKeyConfig } from '@/utils/cursorKeys'

const { t } = useI18n()
const visible = ref(false)
const props = defineProps<{ modelValue: CursorKeyConfig[] }>()
const emit = defineEmits<{ 'update:modelValue': [CursorKeyConfig[]] }>()
function update(i: number, fields: Partial<CursorKeyConfig>) {
  emit('update:modelValue', props.modelValue.map((row, n) => i === n ? { ...row, ...fields } : row))
}
</script>
