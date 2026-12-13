import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { LogItem, ListType, LogsResponse, CleanType } from '../types'
import api, { API_BASE } from '../services/api'
import { useStatusStore } from './useStatusStore'
import { safeErrorMessage } from '../utils/request'

export interface LogTab {
  id: string
  title: string
  content: string
  filePath: string
  displayPath?: string
  isDocker: boolean
  truncated: boolean
  hasMore: boolean
  totalLines: number
  /**
   * 打开这个标签页时来自「内容搜索」的关键词。
   *
   * 查看器据此在文件内预填搜索并高亮：从全局搜索点进来的场景，用户真正想看的是
   * 那一行附近的上下文，而不是文件末尾。切回该标签页时会重新应用。
   */
  initialSearch?: string
  /** initialSearch 是否按正则解释（与内容搜索的模式保持一致）。 */
  initialSearchRegex?: boolean
}

export const useLogsStore = defineStore('logs', () => {
  const logList = ref<LogItem[]>([])
  const listType = ref<ListType>('logs')
  const showLogModal = ref(false)
  const showCleanModal = ref(false)
  const showUninstalledCleanModal = ref(false)
  const showSearchModal = ref(false)
  const logContent = ref('')
  const logTitle = ref('')
  const filterEnabled = ref(true)
  const logTruncated = ref(false)
  const logHasMore = ref(false)
  const logTotalLines = ref(0)
  const logCurrentPath = ref('')
  const logIsDocker = ref(false)
  // 当前标签页要预填的搜索词（来自内容搜索），空串表示没有。
  const logInitialSearch = ref('')
  const logInitialSearchRegex = ref(false)

  const logTabs = ref<LogTab[]>([])
  const activeTabId = ref<string>('')
  const activeTab = computed(() => logTabs.value.find(t => t.id === activeTabId.value) || null)

  async function loadFilterStatus(): Promise<void> {
    try {
      const data = await api.get<{ enabled: boolean }>('/api/settings/filter')
      filterEnabled.value = data.enabled !== false
    } catch {
      filterEnabled.value = true
    }
  }

  async function toggleFilter(): Promise<void> {
    const { setStatus } = useStatusStore()
    filterEnabled.value = !filterEnabled.value
    try {
      await api.post('/api/settings/filter', { enabled: filterEnabled.value })
      setStatus(filterEnabled.value ? '敏感信息过滤已启用' : '敏感信息过滤已禁用', 'success')
    } catch (e) {
      setStatus('设置保存失败: ' + safeErrorMessage(e), 'error')
    }
  }

  async function listLogs(): Promise<void> {
    const { setStatus } = useStatusStore()
    listType.value = 'logs'
    setStatus('正在列出日志文件...', 'loading')
    try {
      const data = await api.get<LogsResponse>('/api/logs/list?limit=100')
      logList.value = (data.logs || []).map(log => ({
        ...log,
        showActions: true
      }))
      setStatus(`找到 ${data.total} 个日志文件`, 'success')
    } catch (e) {
      setStatus('列出日志失败: ' + safeErrorMessage(e), 'error')
    }
  }

  async function searchLogs(type: 'size' | 'name', threshold: string, pattern: string): Promise<void> {
    const { setStatus } = useStatusStore()
    listType.value = 'logs'
    showSearchModal.value = false

    if (type === 'size') {
      setStatus('正在查找大日志文件...', 'loading')
      try {
        const data = await api.get<LogsResponse>(`/api/logs/search?type=size&threshold=${encodeURIComponent(threshold)}&limit=50`)
        logList.value = (data.logs || []).map(log => ({
          ...log,
          showActions: true
        }))
        setStatus(`找到 ${(data.logs || []).length} 个大日志文件`, 'success')
      } catch (e) {
        setStatus('查找失败: ' + safeErrorMessage(e), 'error')
      }
    } else if (type === 'name') {
      setStatus('正在按名称查找日志文件...', 'loading')
      try {
        const data = await api.get<LogsResponse>(`/api/logs/search?type=name&pattern=${encodeURIComponent(pattern)}&limit=50`)
        logList.value = (data.logs || []).map(log => ({
          ...log,
          showActions: true
        }))
        setStatus(`找到 ${data.total} 个匹配的日志文件`, 'success')
      } catch (e) {
        setStatus('查找失败: ' + safeErrorMessage(e), 'error')
      }
    }
  }

  /**
   * 打开一个日志文件。
   *
   * `initialSearch` 来自「内容搜索」：点击某条命中时传入关键词，查看器打开后
   * 会在文件内预填这个搜索并高亮，让用户立刻看到那行附近的上下文。
   * 已打开的标签页也会被更新（同一次搜索换了关键词也要重新高亮）。
   */
  async function viewLog(
    path: string,
    maxLines: number = 5000,
    initialSearch: string = '',
    initialSearchRegex: boolean = false
  ): Promise<void> {
    const { setStatus } = useStatusStore()
    const existing = logTabs.value.find(t => t.filePath === path && !t.isDocker)
    if (existing) {
      existing.initialSearch = initialSearch
      existing.initialSearchRegex = initialSearchRegex
      activeTabId.value = existing.id
      syncFromActiveTab()
      showLogModal.value = true
      return
    }
    setStatus('正在加载日志内容...', 'loading')
    try {
      const data = await api.get<{
        content: string
        totalLines?: number
        truncated?: boolean
        hasMore?: boolean
      }>(`/api/log/content?path=${encodeURIComponent(path)}&maxLines=${maxLines}`)
      // P2: Use displayPath for title if available from the list
      const logItem = logList.value.find(l => l.path === path)
      const displayName = (logItem as any)?.displayPath || path
      const tab: LogTab = {
        id: `log_${Date.now()}`,
        title: displayName.split('/').pop() || path,
        content: data.content || '(空文件)',
        filePath: path,
        displayPath: displayName,
        isDocker: false,
        totalLines: data.totalLines || 0,
        truncated: data.truncated || false,
        hasMore: data.hasMore || false,
        initialSearch,
        initialSearchRegex
      }
      addTab(tab)
      showLogModal.value = true
      setStatus('日志加载完成', 'success')
    } catch (e) {
      setStatus('加载失败: ' + safeErrorMessage(e), 'error')
    }
  }

  async function loadAllLines(): Promise<void> {
    if (!logCurrentPath.value) return
    const { setStatus } = useStatusStore()
    setStatus('正在加载全部日志...', 'loading')
    try {
      const data = await api.get<{
        content: string
        totalLines?: number
        truncated?: boolean
        hasMore?: boolean
      }>(`/api/log/content?path=${encodeURIComponent(logCurrentPath.value)}&maxLines=200000`)
      logContent.value = data.content || '(空文件)'
      logTotalLines.value = data.totalLines || 0
      logTruncated.value = data.truncated || false
      logHasMore.value = data.hasMore || false
      setStatus('日志加载完成', 'success')
    } catch (e) {
      setStatus('加载失败: ' + safeErrorMessage(e), 'error')
    }
  }

  async function truncateLog(path: string): Promise<boolean> {
    const { setStatus, confirm } = useStatusStore()
    const confirmed = await confirm({
      title: '清空日志',
      message: '确定要清空此日志文件吗？',
      type: 'warning',
      confirmText: '清空'
    })
    if (!confirmed) return false

    setStatus('正在清空日志...', 'loading')
    try {
      await api.post('/api/log/truncate', { path })
      setStatus('日志已清空', 'success')
      return true
    } catch (e) {
      setStatus('清空失败: ' + safeErrorMessage(e), 'error')
      return false
    }
  }

  async function deleteLog(path: string): Promise<boolean> {
    const { setStatus, confirm } = useStatusStore()
    const confirmed = await confirm({
      title: '删除日志',
      message: '确定要删除此日志文件吗？此操作不可恢复！',
      type: 'danger',
      confirmText: '删除'
    })
    if (!confirmed) return false

    setStatus('正在删除日志文件...', 'loading')
    try {
      await api.post('/api/log/delete', { path })
      logList.value = logList.value.filter(log => log.path !== path)
      setStatus('日志文件已删除', 'success')
      return true
    } catch (e) {
      setStatus('删除失败: ' + safeErrorMessage(e), 'error')
      return false
    }
  }

  async function executeClean(type: string, threshold: string, days: number | null): Promise<void> {
    const { setStatus } = useStatusStore()
    showCleanModal.value = false
    setStatus('正在清理日志...', 'loading')
    try {
      const payload: Record<string, unknown> = { type }
      if (type === 'truncate' || type === 'truncateLarge') {
        payload.threshold = threshold
        payload.action = 'truncate'
      } else if (type === 'deleteOld') {
        payload.days = days
        payload.action = 'delete'
      } else if (type === 'deleteUninstalled') {
        payload.action = 'deleteUninstalled'
      }
      const data = await api.post<{ cleaned: number }>('/api/logs/clean', payload)
      setStatus(`清理完成，共处理 ${data.cleaned} 个文件`, 'success')
    } catch (e) {
      setStatus('清理失败: ' + safeErrorMessage(e), 'error')
    }
  }

  function clearList(): void {
    const { setStatus } = useStatusStore()
    logList.value = []
    listType.value = 'logs'
    setStatus('就绪', 'success')
  }

  async function cleanEmptyDirs(): Promise<void> {
    const { setStatus, confirm } = useStatusStore()
    showUninstalledCleanModal.value = false
    const confirmed = await confirm({
      title: '清理空文件夹',
      message: '确定要删除已卸载应用的空文件夹吗？\n\n将检查以下目录：\n/vol1/@appcenter\n/vol1/@appconf\n/vol1/@appdata\n/vol1/@apphome\n/vol1/@appmeta\n/vol1/@apptemp\n/vol1/@appshare',
      type: 'warning',
      confirmText: '开始清理'
    })
    if (!confirmed) return

    setStatus('正在清理空文件夹...', 'loading')
    try {
      const data = await api.post<{ cleaned: number; dirs: string[]; errors: string[] }>('/api/dirs/clean-empty')
      if (data.errors && data.errors.length > 0) {
        setStatus(`清理完成，删除 ${data.cleaned} 个文件夹，但有 ${data.errors.length} 个错误`, 'warning')
      } else if (data.cleaned === 0) {
        setStatus('没有找到需要清理的空文件夹', 'success')
      } else {
        setStatus(`清理完成，共删除 ${data.cleaned} 个空文件夹`, 'success')
      }
    } catch (e) {
      setStatus('清理失败: ' + safeErrorMessage(e), 'error')
    }
  }

  interface UninstalledCleanSelection {
    dirs: string[]
    links: string[]
    users: string[]
    retentionHours: number
    includeInstallDirs?: boolean
  }

  async function cleanUninstalledDirs(sel?: UninstalledCleanSelection): Promise<void> {
    const { setStatus, confirm } = useStatusStore()
    showUninstalledCleanModal.value = false
    const dirs = sel?.dirs || []
    const links = sel?.links || []
    const users = sel?.users || []
    const retentionHours = sel?.retentionHours || 24
    const includeInstallDirs = sel?.includeInstallDirs === true

    const parts: string[] = []
    if (dirs.length) parts.push(`${dirs.length} 个残留目录（移入回收站）`)
    if (links.length) parts.push(`${links.length} 个残留符号链接（直接删除）`)
    if (users.length) parts.push(`${users.length} 个遗留系统账号（直接删除）`)
    if (parts.length === 0) return

    const confirmed = await confirm({
      title: '清理已卸载应用残留',
      message: `将清理已卸载应用的：\n${parts.join('\n')}\n\n残留目录在 ${retentionHours} 小时内可从回收站还原，到期自动清空。\n只会处理已卸载应用，不会影响已安装应用。${
        includeInstallDirs ? '\n已包含应用安装目录（@appcenter、/var/apps）中的残留：这些是程序本体，重装应用即可恢复。' : ''
      }`,
      type: 'danger',
      confirmText: '确认清理'
    })
    if (!confirmed) return

    setStatus('正在清理已卸载应用残留...', 'loading')
    try {
      const data = await api.post<{
        moved: number
        dirs: string[]
        linksRemoved: string[]
        usersRemoved: string[]
        errors: string[]
        message: string
      }>('/api/dirs/clean-uninstalled-trash', { dirs, links, users, includeInstallDirs })
      const total = data.moved + (data.linksRemoved?.length || 0) + (data.usersRemoved?.length || 0)
      if (data.errors && data.errors.length > 0) {
        setStatus(`已清理 ${total} 项，但有 ${data.errors.length} 个错误：${data.errors.join('；')}`, 'warning')
      } else if (total === 0) {
        setStatus('没有找到需要清理的残留', 'success')
      } else {
        setStatus(data.message || `已清理 ${total} 项残留`, 'success')
      }
    } catch (e) {
      setStatus('清理失败: ' + safeErrorMessage(e), 'error')
    }
  }

  function addTab(tab: LogTab): void {
    const existing = logTabs.value.find(t => t.filePath === tab.filePath && t.isDocker === tab.isDocker)
    if (existing) {
      activeTabId.value = existing.id
      syncFromActiveTab()
      return
    }
    logTabs.value.push(tab)
    activeTabId.value = tab.id
    syncFromActiveTab()
  }

  function removeTab(tabId: string): void {
    const idx = logTabs.value.findIndex(t => t.id === tabId)
    if (idx === -1) return
    logTabs.value.splice(idx, 1)
    if (logTabs.value.length === 0) {
      activeTabId.value = ''
      showLogModal.value = false
      return
    }
    if (activeTabId.value === tabId) {
      const newIdx = Math.min(idx, logTabs.value.length - 1)
      activeTabId.value = logTabs.value[newIdx].id
      syncFromActiveTab()
    }
  }

  function switchTab(tabId: string): void {
    syncToTab(activeTabId.value)
    activeTabId.value = tabId
    syncFromActiveTab()
  }

  function syncFromActiveTab(): void {
    const tab = activeTab.value
    if (!tab) return
    logTitle.value = tab.title
    logContent.value = tab.content
    logCurrentPath.value = tab.filePath
    logIsDocker.value = tab.isDocker
    logTotalLines.value = tab.totalLines
    logTruncated.value = tab.truncated
    logHasMore.value = tab.hasMore
    logInitialSearch.value = tab.initialSearch || ''
    logInitialSearchRegex.value = tab.initialSearchRegex || false
  }

  function syncToTab(tabId: string): void {
    const tab = logTabs.value.find(t => t.id === tabId)
    if (!tab) return
    tab.title = logTitle.value
    tab.content = logContent.value
    tab.filePath = logCurrentPath.value
    tab.isDocker = logIsDocker.value
    tab.totalLines = logTotalLines.value
    tab.truncated = logTruncated.value
    tab.hasMore = logHasMore.value
    tab.initialSearch = logInitialSearch.value
    tab.initialSearchRegex = logInitialSearchRegex.value
  }

  async function exportLog(path: string, format: string = 'txt', isDocker: boolean = false): Promise<void> {
    const { setStatus } = useStatusStore()
    const allowedFormats = ['txt', 'json', 'csv']
    const safeFormat = allowedFormats.includes(format) ? format : 'txt'
    setStatus('正在导出日志...', 'loading')
    try {
      const baseApi = isDocker
        ? `/api/docker/export?container=${encodeURIComponent(path)}&format=${encodeURIComponent(safeFormat)}`
        : `/api/log/export?path=${encodeURIComponent(path)}&format=${encodeURIComponent(safeFormat)}`
      const url = `${window.location.origin}${API_BASE}${baseApi}`
      const csrfToken = api.getCSRFToken()
      const response = await fetch(url, {
        credentials: 'include',
        headers: {
          'X-Requested-With': 'XMLHttpRequest',
          ...(csrfToken ? { 'X-CSRF-Token': csrfToken } : {})
        }
      })
      if (!response.ok) {
        throw new Error(`导出失败: HTTP ${response.status}`)
      }
      const blob = await response.blob()
      const disposition = response.headers.get('Content-Disposition')
      let filename = `log_export.${safeFormat}`
      if (disposition) {
        const match = disposition.match(/filename[^;=\n]*=((["']).*?\2|[^;\n]*)/)
        if (match && match[1]) {
          filename = match[1].replace(/["']/g, '')
        }
      }
      const link = document.createElement('a')
      link.href = URL.createObjectURL(blob)
      link.download = filename
      link.click()
      URL.revokeObjectURL(link.href)
      setStatus('日志导出成功', 'success')
    } catch (e) {
      setStatus('导出失败: ' + safeErrorMessage(e), 'error')
    }
  }

  async function reloadActiveTab(): Promise<void> {
    const tab = activeTab.value
    if (!tab || tab.isDocker) return
    try {
      const data = await api.get<{
        content: string
        totalLines?: number
        truncated?: boolean
        hasMore?: boolean
      }>(`/api/log/content?path=${encodeURIComponent(tab.filePath)}&maxLines=5000`)
      tab.content = data.content || '(空文件)'
      tab.totalLines = data.totalLines || 0
      tab.truncated = data.truncated || false
      tab.hasMore = data.hasMore || false
      syncFromActiveTab()
    } catch {
      // ignore
    }
  }

  return {
    logList,
    listType,
    showLogModal,
    showCleanModal,
    showUninstalledCleanModal,
    showSearchModal,
    logContent,
    logTitle,
    filterEnabled,
    logTruncated,
    logHasMore,
    logTotalLines,
    logCurrentPath,
    logIsDocker,
    logInitialSearch,
    logInitialSearchRegex,
    logTabs,
    activeTabId,
    activeTab,
    loadFilterStatus,
    toggleFilter,
    listLogs,
    searchLogs,
    viewLog,
    loadAllLines,
    truncateLog,
    deleteLog,
    executeClean,
    cleanEmptyDirs,
    cleanUninstalledDirs,
    exportLog,
    clearList,
    addTab,
    removeTab,
    switchTab,
    reloadActiveTab
  }
})
