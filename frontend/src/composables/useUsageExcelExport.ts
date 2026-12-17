import { onUnmounted, reactive } from 'vue'
import { useI18n } from 'vue-i18n'
import { saveAs } from 'file-saver'
import { useAppStore } from '@/stores/app'
import type { PaginatedResponse } from '@/types'

interface ExcelExport<T> {
  filename: string
  sheetName: string
  headers: string[]
  loadPage: (page: number, signal: AbortSignal) => Promise<PaginatedResponse<T>>
  toRow: (item: T) => (string | number | null | undefined)[]
}

export function useUsageExcelExport() {
  const appStore = useAppStore()
  const { t } = useI18n()
  const exportProgress = reactive({ show: false, progress: 0, current: 0, total: 0, estimatedTime: '' })
  let controller: AbortController | null = null
  const cancelExport = () => controller?.abort()
  onUnmounted(cancelExport)

  async function exportExcel<T extends { id: number }>(options: ExcelExport<T>) {
    if (controller) return
    controller = new AbortController()
    const { signal } = controller
    Object.assign(exportProgress, { show: true, progress: 0, current: 0, total: 0 })
    try {
      const XLSX = await import('xlsx')
      const sheet = XLSX.utils.aoa_to_sheet([options.headers])
      const seen = new Set<number>()
      const loadPage = async (page: number) => {
        for (let attempt = 0; ; attempt++) {
          try {
            return await options.loadPage(page, signal)
          } catch (error: any) {
            if (signal.aborted || error?.status !== 429 || attempt >= 3) throw error
            const seconds = Math.min(Math.max(error.retry_after_seconds ?? 60, 1), 60)
            appStore.showInfo(t('usage.exportRateLimited', { seconds }))
            await new Promise<void>((resolve) => {
              const timer = window.setTimeout(resolve, seconds * 1000)
              signal.addEventListener('abort', () => {
                window.clearTimeout(timer)
                resolve()
              }, { once: true })
            })
            if (signal.aborted) return null
          }
        }
      }
      appStore.showInfo(t('usage.preparingExport'))
      for (let page = 1; !signal.aborted; page++) {
        const response = await loadPage(page)
        if (!response) return
        const { items, total } = response
        if (signal.aborted) return
        if (page === 1) {
          if (!total) {
            appStore.showWarning(t('usage.noDataToExport'))
            return
          }
          exportProgress.total = total
        }

        // 新记录可能使相邻页重叠。按首次查询的总数收集，避免重复行和不完整的下载。
        const rows = []
        for (const item of items) {
          if (item.id != null && seen.has(item.id)) continue
          if (item.id != null) seen.add(item.id)
          rows.push(options.toRow(item))
          if (exportProgress.current + rows.length >= exportProgress.total) break
        }
        if (!rows.length) throw new Error('No more records before reaching the export total')
        XLSX.utils.sheet_add_aoa(sheet, rows, { origin: -1 })
        exportProgress.current += rows.length
        exportProgress.progress = Math.round(100 * exportProgress.current / exportProgress.total)
        if (exportProgress.current >= exportProgress.total) break
      }
      if (signal.aborted) return
      if (sheet['!ref']) sheet['!autofilter'] = { ref: sheet['!ref'] }
      const workbook = XLSX.utils.book_new()
      XLSX.utils.book_append_sheet(workbook, sheet, options.sheetName)
      const data = XLSX.write(workbook, { bookType: 'xlsx', type: 'array' })
      saveAs(new Blob([data], { type: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet' }), options.filename)
      appStore.showSuccess(t('usage.exportSuccess'))
    } catch (error) {
      if (signal.aborted) return
      console.error('Failed to export Excel:', error)
      appStore.showError(t('usage.exportFailed'))
    } finally {
      controller = null
      exportProgress.show = false
    }
  }

  return { exportExcel, exportProgress, cancelExport }
}
