<template>
  <fieldset class="space-y-2">
    <legend class="input-label">{{ t('admin.accounts.cursorIdentityReplies.label') }}</legend>
    <p class="text-xs text-gray-500 dark:text-gray-400">
      {{ t('admin.accounts.cursorIdentityReplies.hint') }}
    </p>
    <div v-for="(reply, index) in modelValue" :key="index" class="flex items-start gap-2">
      <textarea
        :value="reply"
        :aria-label="t('admin.accounts.cursorIdentityReplies.entry', { n: index + 1 })"
        class="input flex-1"
        maxlength="2000"
        rows="2"
        @input="updateReply(index, ($event.target as HTMLTextAreaElement).value)"
      />
      <button
        type="button"
        class="btn btn-secondary"
        :aria-label="t('admin.accounts.cursorIdentityReplies.removeEntry', { n: index + 1 })"
        @click="emit('update:modelValue', modelValue.filter((_, i) => i !== index))"
      >
        {{ t('common.remove') }}
      </button>
    </div>
    <button
      type="button"
      class="btn btn-secondary disabled:cursor-not-allowed disabled:opacity-60"
      :disabled="modelValue.length >= 50"
      @click="emit('update:modelValue', [...modelValue, ''])"
    >
      {{ t('admin.accounts.cursorIdentityReplies.add') }}
    </button>
  </fieldset>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'

const props = defineProps<{ modelValue: string[] }>()
const emit = defineEmits<{ 'update:modelValue': [string[]] }>()
const { t } = useI18n()

function updateReply(index: number, value: string) {
  emit('update:modelValue', props.modelValue.map((reply, i) => i === index ? value : reply))
}
</script>
