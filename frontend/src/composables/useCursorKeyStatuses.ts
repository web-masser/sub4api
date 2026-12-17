import { computed, ref, watch } from 'vue'
import { useDocumentVisibility } from '@vueuse/core'
import { adminAPI } from '@/api/admin'
import type { AccountListItem } from '@/types'
import type { CursorKeyStatus } from '@/utils/cursorKeys'

// Keep live values out of the account objects shared with the edit dialog.
export function useCursorKeyStatuses(renderedRows: () => AccountListItem[]) {
  const visibility = useDocumentVisibility()
  const live = ref<Record<number, CursorKeyStatus[]>>({})
  const stale = ref(false)
  const cursorRows = computed(() => visibility.value === 'hidden' ? [] : renderedRows()
    .filter(row => row.platform === 'cursor' && row.type === 'apikey'))
  watch(
    () => cursorRows.value.map(row => `${row.id}:${row.updated_at ?? ''}`).join(','),
    (_, __, onCleanup) => {
      live.value = {}
      stale.value = false
      const ids = cursorRows.value.map(row => row.id)
      if (!ids.length) return
      const controller = new AbortController()
      let timer: ReturnType<typeof setTimeout>
      const poll = async () => {
        try {
          const next: Record<number, CursorKeyStatus[]> = {}
          for (let i = 0; i < ids.length; i += 100) {
            const batch = await adminAPI.accounts.getCursorKeyStatuses(ids.slice(i, i + 100), controller.signal)
            if (controller.signal.aborted) return
            Object.assign(next, batch)
          }
          live.value = next
          stale.value = false
        } catch {
          if (!controller.signal.aborted) stale.value = true
        } finally {
          if (!controller.signal.aborted) timer = setTimeout(poll, stale.value ? 10000 : 3000)
        }
      }
      // The list already includes the initial snapshot. Debounce scroll changes.
      timer = setTimeout(poll, 300)
      onCleanup(() => {
        clearTimeout(timer)
        controller.abort()
      })
    },
    { immediate: true }
  )
  return { live, stale }
}
