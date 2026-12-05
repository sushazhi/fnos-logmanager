<template>
  <div class="hm-overlay-base" @click.self="$emit('close')">
    <div class="modal-content hm-modal-base grep-modal">
      <div class="modal-header">
        日志内容搜索
        <button class="close-btn" @click="$emit('close')" title="关闭">×</button>
      </div>

      <div class="modal-body">
        <div class="search-row">
          <input
            ref="queryInput"
            v-model="query"
            type="text"
            class="query-input"
            placeholder="输入要查找的内容（可粘一整段报错文本）"
            @keyup.enter="runSearch"
          >
          <button class="hm-ripple-btn search-btn" :disabled="running || !query.trim()" @click="runSearch">
            {{ running ? '搜索中…' : '搜索' }}
          </button>
        </div>

        <div class="options-row">
          <div class="segment">
            <button :class="{ active: mode === 'keyword' }" @click="mode = 'keyword'">关键词</button>
            <button :class="{ active: mode === 'regex' }" @click="mode = 'regex'">正则</button>
          </div>
          <label class="check">
            <input v-model="caseSensitive" type="checkbox">
            区分大小写
          </label>
          <label class="inline-field">
            应用
            <input v-model="appFilter" type="text" placeholder="如 moviepilot" class="mini-input">
          </label>
          <label class="inline-field">
            上限
            <select v-model.number="maxMatches" class="mini-select">
              <option :value="100">100</option>
              <option :value="200">200</option>
              <option :value="500">500</option>
              <option :value="1000">1000</option>
            </select>
          </label>
        </div>

        <p class="scope-hint">
          搜索范围是文件列表里的同一批日志目录（已跳过 node_modules / venv 等依赖缓存）。
        </p>

        <div v-if="running" class="running">
          <span class="spinner"></span>
          正在扫描日志文件…较大目录需要几秒
        </div>

        <div v-else-if="error" class="error-box">
          {{ error }}
        </div>

        <template v-else-if="result">
          <div class="summary">
            <span v-if="result.totalMatches > 0">
              命中 <b>{{ result.totalMatches }}</b> 处，分布在 {{ files.length }} 个文件
            </span>
            <span v-else>没有匹配到内容</span>
            <span class="muted">
              扫描 {{ result.filesScanned }} 个文件 / {{ formatBytes(result.bytesScanned) }}，
              用时 {{ result.elapsedMs }} ms
            </span>
          </div>

          <p v-if="result.truncated" class="truncate-hint">
            ⚠ 结果不完整{{ result.outOfTime ? '（扫描超时）' : '' }}：
            {{ truncateReason }}
          </p>
          <p v-if="result.filesSkipped > 0" class="truncate-hint">
            另有 {{ result.filesSkipped }} 个文件未能参与匹配（二进制或不可读）。
          </p>
          <p v-if="result.appliedFilter === 'sensitive'" class="truncate-hint">
            命中内容已按「敏感信息过滤」设置脱敏。
          </p>

          <div v-if="files.length" class="results">
            <div v-for="f in files" :key="f.path" class="file-group">
              <div class="file-head">
                <button class="file-open" :title="f.path" @click="openFile(f.path)">
                  <span class="app-chip" v-if="f.appName">{{ f.appName }}</span>
                  <span class="file-path">{{ f.displayPath || f.path }}</span>
                </button>
                <span class="file-meta">
                  {{ f.matches }} 处<template v-if="f.truncated">+</template> · {{ f.sizeFormatted }}
                </span>
              </div>
              <button
                v-for="m in matchesOf(f.path)"
                :key="f.path + ':' + m.line"
                class="hit-row"
                :title="'在查看器中打开第 ' + m.line + ' 行'"
                @click="openHit(m)"
              >
                <span class="hit-line">{{ m.line }}</span>
                <span class="hit-text" v-html="renderHit(m.text)"></span>
              </button>
              <div v-if="f.truncated" class="file-more">
                该文件命中过多，仅显示前 {{ matchesOf(f.path).length }} 处
              </div>
            </div>
          </div>
        </template>

        <div v-else class="idle">
          输入关键词后回车或点「搜索」。支持正则（如 <code>timeout|refused</code>）。
        </div>
      </div>

      <div class="modal-footer">
        <button class="secondary hm-ripple-btn" @click="$emit('close')">关闭</button>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, ref } from 'vue'
import DOMPurify from 'dompurify'
import { grepApi, type GrepMatch, type GrepResult } from '../services/api'

const emit = defineEmits<{
  close: []
  /** 打开命中：file 路径 + 关键词，交给查看器预填搜索并高亮。 */
  open: [payload: { path: string; line: number; query: string; regex: boolean }]
}>()

const query = ref('')
const mode = ref<'keyword' | 'regex'>('keyword')
const caseSensitive = ref(false)
const appFilter = ref('')
const maxMatches = ref(200)

const running = ref(false)
const error = ref('')
const result = ref<GrepResult | null>(null)
const queryInput = ref<HTMLInputElement | null>(null)

onMounted(() => {
  nextTick(() => queryInput.value?.focus())
})

// 服务端已保证是空数组；这里再兜一层，避免旧版服务端返回 null 时模板抛错。
const files = computed(() => result.value?.files || [])

// 按文件聚合命中：服务端已按「命中多的文件在前」排序，这里只做分桶，保持顺序。
const matchesByFile = computed(() => {
  const map = new Map<string, GrepMatch[]>()
  for (const m of result.value?.matches || []) {
    const list = map.get(m.path)
    if (list) list.push(m)
    else map.set(m.path, [m])
  }
  return map
})

function matchesOf(path: string): GrepMatch[] {
  return matchesByFile.value.get(path) || []
}

const truncateReason = computed(() => {
  if (!result.value) return ''
  const parts: string[] = []
  if (result.value.outOfTime) parts.push('达到时间上限')
  if (result.value.skippedLarge > 0) parts.push(`${result.value.skippedLarge} 个文件过大被跳过`)
  if (result.value.totalMatches > result.value.matches.length) {
    parts.push(`仅返回前 ${result.value.matches.length} 处命中`)
  }
  return parts.join('，') || '结果被截断'
})

async function runSearch(): Promise<void> {
  const q = query.value.trim()
  if (!q || running.value) return
  running.value = true
  error.value = ''
  result.value = null
  try {
    result.value = await grepApi.search({
      q,
      regex: mode.value === 'regex',
      caseSensitive: caseSensitive.value,
      app: appFilter.value.trim(),
      maxMatches: maxMatches.value
    })
  } catch (e) {
    const raw = e instanceof Error ? e.message : String(e)
    // 后端对「正在搜索」返回 429，对非法正则返回 400，两者都要说清楚。
    if (/429|过于频繁|在进行/.test(raw)) {
      error.value = '已有内容搜索在进行，请稍等几秒再试。'
    } else {
      error.value = '搜索失败: ' + raw
    }
  } finally {
    running.value = false
  }
}

function openHit(m: GrepMatch): void {
  emit('open', {
    path: m.path,
    line: m.line,
    query: query.value.trim(),
    regex: mode.value === 'regex'
  })
}

function openFile(path: string): void {
  emit('open', { path, line: 0, query: query.value.trim(), regex: mode.value === 'regex' })
}

function formatBytes(bytes: number): string {
  if (!bytes) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let v = bytes
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(i === 0 ? 0 : 1)} ${units[i]}`
}

function escapeHtml(text: string): string {
  return text
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

/**
 * 渲染命中行并高亮关键词。
 *
 * 先在**原文**上定位匹配区间，再按区间拼接已转义的 HTML：若先转义再匹配，
 * `&lt;` 这类实体的长度与原文不同，高亮位置会整体错位。
 */
function renderHit(text: string): string {
  const q = query.value.trim()
  if (!q) return escapeHtml(text)

  let re: RegExp
  try {
    const src = mode.value === 'regex' ? q : q.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    re = new RegExp(src, caseSensitive.value ? 'g' : 'gi')
  } catch {
    return escapeHtml(text)
  }

  let html = ''
  let last = 0
  let guard = 0
  let m: RegExpExecArray | null
  while ((m = re.exec(text)) !== null) {
    // 零宽匹配会让 exec 原地打转，必须手动推进 lastIndex。
    if (m[0] === '') {
      re.lastIndex++
      continue
    }
    if (++guard > 200) break
    html += escapeHtml(text.slice(last, m.index))
    html += '<mark>' + escapeHtml(m[0]) + '</mark>'
    last = m.index + m[0].length
  }
  html += escapeHtml(text.slice(last))
  return DOMPurify.sanitize(html, { ALLOWED_TAGS: ['mark'], ALLOWED_ATTR: [] })
}
</script>

<style scoped>
.grep-modal {
  width: 92%;
  max-width: 960px;
  max-height: 86vh;
  display: flex;
  flex-direction: column;
  padding: var(--spacing-xl);
}

.modal-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: var(--font-size-xl);
  font-weight: var(--font-weight-semibold);
  padding-bottom: var(--spacing-sm);
  border-bottom: 1px solid var(--divider-color);
  color: var(--text-color-1);
}

.close-btn {
  background: none;
  border: none;
  font-size: 22px;
  line-height: 1;
  color: var(--text-color-2);
  cursor: pointer;
}

.modal-body {
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  padding-top: var(--spacing-md);
}

.search-row {
  display: flex;
  gap: var(--spacing-sm);
}

.query-input {
  flex: 1;
  padding: 10px var(--spacing-md);
  border: 1px solid var(--glass-border);
  border-radius: var(--radius-sm);
  background: var(--glass-bg);
  color: var(--text-color-1);
  font-size: var(--font-size-md);
  font-family: var(--font-family);
}

.query-input:focus {
  outline: none;
  border-color: var(--glass-border-strong);
  box-shadow: var(--focus-ring);
}

.search-btn {
  padding: 10px var(--spacing-lg);
  border: none;
  border-radius: var(--radius-sm);
  background: var(--primary-gradient);
  color: var(--text-color-on-primary);
  font-size: var(--font-size-md);
  font-weight: var(--font-weight-medium);
  cursor: pointer;
  white-space: nowrap;
}

.search-btn:disabled {
  opacity: 0.6;
  cursor: default;
}

.options-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--spacing-md);
  margin-top: var(--spacing-sm);
  font-size: var(--font-size-sm);
  color: var(--text-color-2);
}

.segment {
  display: inline-flex;
  border: 1px solid var(--glass-border);
  border-radius: var(--radius-sm);
  overflow: hidden;
}

.segment button {
  padding: 4px 12px;
  border: none;
  background: transparent;
  color: var(--text-color-2);
  cursor: pointer;
  font-size: var(--font-size-sm);
}

.segment button.active {
  background: var(--glass-bg-strong);
  color: var(--text-color-1);
  font-weight: var(--font-weight-medium);
}

.check {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  cursor: pointer;
}

.inline-field {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.mini-input,
.mini-select {
  padding: 4px 8px;
  border: 1px solid var(--glass-border);
  border-radius: var(--radius-xs);
  background: var(--glass-bg);
  color: var(--text-color-1);
  font-size: var(--font-size-sm);
}

.mini-input {
  width: 130px;
}

.scope-hint {
  margin: var(--spacing-sm) 0 0;
  font-size: var(--font-size-xs);
  color: var(--text-color-3);
}

.running,
.idle {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: var(--spacing-xl);
  color: var(--text-color-2);
  font-size: var(--font-size-md);
}

.spinner {
  width: 14px;
  height: 14px;
  border: 2px solid var(--glass-border-strong);
  border-top-color: var(--primary-color);
  border-radius: 50%;
  animation: spin 0.8s linear infinite;
}

@keyframes spin {
  to { transform: rotate(360deg); }
}

.error-box {
  margin-top: var(--spacing-md);
  padding: var(--spacing-sm) var(--spacing-md);
  border-radius: var(--radius-sm);
  background: var(--error-bg);
  color: var(--error-color);
  font-size: var(--font-size-sm);
}

.summary {
  display: flex;
  flex-wrap: wrap;
  gap: var(--spacing-md);
  margin-top: var(--spacing-md);
  font-size: var(--font-size-sm);
  color: var(--text-color-1);
}

.muted {
  color: var(--text-color-3);
}

.truncate-hint {
  margin: 6px 0 0;
  font-size: var(--font-size-xs);
  color: var(--warning-color);
}

.results {
  margin-top: var(--spacing-md);
  display: flex;
  flex-direction: column;
  gap: var(--spacing-md);
}

.file-group {
  border: 1px solid var(--divider-color);
  border-radius: var(--radius-md);
  overflow: hidden;
}

.file-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--spacing-sm);
  padding: 8px var(--spacing-md);
  background: var(--glass-bg);
}

.file-open {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  background: none;
  border: none;
  color: var(--text-color-1);
  cursor: pointer;
  font-size: var(--font-size-sm);
  text-align: left;
}

.file-path {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.file-open:hover .file-path {
  color: var(--primary-color);
  text-decoration: underline;
}

.app-chip {
  flex: none;
  padding: 1px 8px;
  border-radius: var(--radius-full);
  background: var(--info-bg, rgba(128, 128, 128, 0.12));
  font-size: var(--font-size-xs);
  color: var(--text-color-2);
}

.file-meta {
  flex: none;
  font-size: var(--font-size-xs);
  color: var(--text-color-3);
}

.hit-row {
  display: flex;
  gap: var(--spacing-sm);
  width: 100%;
  padding: 6px var(--spacing-md);
  border: none;
  border-top: 1px solid var(--divider-color);
  background: transparent;
  color: var(--text-color-1);
  font-family: var(--font-mono);
  font-size: var(--font-size-xs);
  text-align: left;
  cursor: pointer;
}

.hit-row:hover {
  background: var(--glass-bg-strong);
}

.hit-line {
  flex: none;
  min-width: 52px;
  color: var(--text-color-3);
  text-align: right;
}

.hit-text {
  flex: 1;
  min-width: 0;
  overflow-wrap: anywhere;
  white-space: pre-wrap;
}

.hit-text :deep(mark) {
  background: var(--warning-bg);
  color: inherit;
  border-radius: 2px;
}

.file-more {
  padding: 4px var(--spacing-md);
  font-size: var(--font-size-xs);
  color: var(--text-color-3);
  border-top: 1px solid var(--divider-color);
}

.modal-footer {
  display: flex;
  justify-content: flex-end;
  padding-top: var(--spacing-md);
}

.modal-footer button {
  padding: var(--spacing-sm) var(--spacing-lg);
  border-radius: var(--radius-sm);
  cursor: pointer;
  font-size: var(--font-size-md);
}

.modal-footer button.secondary {
  background: var(--glass-bg-strong);
  border: 1px solid var(--glass-border);
  color: var(--text-color-1);
}

@media (max-width: 480px) {
  .grep-modal {
    width: 96%;
    max-height: 90vh;
    padding: var(--spacing-md);
  }

  .search-row {
    flex-direction: column;
  }

  .hit-line {
    min-width: 40px;
  }
}
</style>
