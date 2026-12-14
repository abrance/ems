<script setup lang="ts">
import { computed, nextTick, onMounted, ref } from 'vue'
import type { EChartsOption } from 'echarts'
import PanelBox from '@/components/PanelBox.vue'
import { fetchAlgoReview, runAlgoReview, type AlgoReview, type AlgoReviewPoint } from '@/api/forecast'
import { CHART_COLORS, useECharts } from '@/composables/useECharts'

/**
 * 场景 · 算法回测。
 *
 * 只统计留痕：每天 00:05 写下的当时预测（gd_price_forecast 的 grain=hour 行），
 * 按算法与实际值（gd_home_24h）逐点配对。不重跑模型 —— 数字不会因为今天换了模型而变。
 * 融合（fusion）由后端用 TimesFM / GBM 的点预测均值实时算（LEAR 不参与融合），没有分位带。
 */

const PRESETS = [
  { v: '7', t: '近 7 天', days: 6 },
  { v: '30', t: '近 30 天', days: 29 },
  { v: '90', t: '近 90 天', days: 89 },
  { v: '180', t: '近 180 天', days: 179 },
]

type AlgoId = 'timesfm' | 'gbm' | 'lear' | 'fusion'
interface AlgoDef {
  id: AlgoId
  label: string
  color: string
  kind: 'base' | 'derived'
}

const ALGO_DEFS: AlgoDef[] = [
  { id: 'timesfm', label: 'TimesFM', color: CHART_COLORS.brand, kind: 'base' },
  { id: 'gbm', label: 'GBM', color: CHART_COLORS.blue, kind: 'base' },
  { id: 'lear', label: 'LEAR', color: CHART_COLORS.green, kind: 'base' },
  { id: 'fusion', label: '融合', color: CHART_COLORS.purple, kind: 'derived' },
]
const ALGO_BY_ID = new Map<string, AlgoDef>(ALGO_DEFS.map((a) => [a.id, a]))
const ALGO_ORDER = new Map<string, number>(ALGO_DEFS.map((a, i) => [a.id, i]))
const ALL_ALGO_IDS = ALGO_DEFS.map((a) => a.id)

function byAlgoOrder(a: string, b: string): number {
  return (ALGO_ORDER.get(a) ?? 99) - (ALGO_ORDER.get(b) ?? 99)
}

const market = ref<'ahead' | 'real'>('ahead')
const selected = ref<AlgoId[]>([...ALL_ALGO_IDS])
const toggleHint = ref('')
let toggleHintTimer: number | undefined
const from = ref('')
const to = ref('')
const preset = ref('30')

const data = ref<AlgoReview | null>(null)
const loadedQuery = ref<{ from: string; to: string; market: 'ahead' | 'real' } | null>(null)
const loading = ref(false)
const error = ref('')

const detailDate = ref('')
const detail = ref<AlgoReviewPoint[]>([])
const detailLoading = ref(false)
const detailError = ref('')

type RunStatus = 'idle' | 'running' | 'success' | 'warning' | 'error'

const runStatus = ref<RunStatus>('idle')
const running = computed(() => runStatus.value === 'running')
const runMsg = ref('')
const runSkipped = ref<string[]>([])
const runSkippedOpen = ref(false)
const runRefreshError = ref('')
const runError = ref('')
const runDialogOpen = ref(false)
const runSnapshot = ref<RunSnapshot | null>(null)
const runTriggerEl = ref<HTMLButtonElement>()
const dialogEl = ref<HTMLElement>()
const confirmBtnEl = ref<HTMLButtonElement>()

interface RunSnapshot {
  from: string
  to: string
  market: 'ahead' | 'real'
  days: number
}

const selectedSet = computed(() => new Set<string>(selected.value))
const selectedAlgos = computed(() => ALGO_DEFS.filter((a) => selectedSet.value.has(a.id)))
const visibleSkipped = computed(() => (runSkippedOpen.value ? runSkipped.value : runSkipped.value.slice(0, 8)))

function fmtDay(d: Date): string {
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  return `${y}-${m}-${day}`
}

function applyPreset(days: number) {
  const end = new Date()
  const start = new Date(end)
  start.setDate(start.getDate() - days)
  from.value = fmtDay(start)
  to.value = fmtDay(end)
}

function algoLabel(algo: string): string {
  return ALGO_BY_ID.get(algo)?.label ?? algo
}

function algoColor(algo: string): string {
  return ALGO_BY_ID.get(algo)?.color ?? CHART_COLORS.gray
}

function fmt(v: number | null | undefined, digits = 2): string {
  if (v === null || v === undefined || Number.isNaN(v)) return '—'
  return v.toFixed(digits)
}

function pct(v: number | null | undefined): string {
  if (v === null || v === undefined) return '—'
  return `${v.toFixed(1)}%`
}

const visibleSummary = computed(() =>
  (data.value?.summary ?? [])
    .filter((s) => selectedSet.value.has(s.algo))
    .sort((a, b) => byAlgoOrder(a.algo, b.algo)),
)

const visibleDaily = computed(() => (data.value?.daily ?? []).filter((r) => selectedSet.value.has(r.algo)))
const visibleHourly = computed(() => (data.value?.hourly ?? []).filter((r) => selectedSet.value.has(r.algo)))
const visibleDetail = computed(() => detail.value.filter((p) => selectedSet.value.has(p.algo)))

const hasVisiblePairs = computed(() => visibleSummary.value.some((s) => s.pairs > 0))

const bestMae = computed(() => {
  const rows = visibleSummary.value.filter((s) => s.pairs > 0 && Number.isFinite(s.mae))
  if (!rows.length) return null
  return Math.min(...rows.map((s) => s.mae))
})

const exportStale = computed(() => {
  const q = loadedQuery.value
  if (!q) return true
  return q.from !== from.value || q.to !== to.value || q.market !== market.value
})

const exportDisabled = computed(() => !data.value || !hasVisiblePairs.value || exportStale.value)

const exportHint = computed(() => {
  if (!data.value) return ''
  if (exportStale.value) return '条件已变更，请先查询后再导出'
  if (!hasVisiblePairs.value) return '所选算法无有效配对，无法导出'
  return ''
})

type FreshnessStatus = 'loading' | 'error' | 'unknown' | 'ok' | 'lag' | 'stop'

const freshness = computed<{ status: FreshnessStatus; text: string; detail: string }>(() => {
  if (loading.value) return { status: 'loading', text: '正在获取实际值截止日', detail: '' }
  if (error.value) return { status: 'error', text: '无法获取数据新鲜度', detail: '' }
  const d = data.value
  if (!d) return { status: 'unknown', text: '实际值新鲜度未知', detail: '' }
  const lag = d.lagDays
  if (!d.dataAsOf || !Number.isFinite(lag) || lag < 0) {
    return { status: 'unknown', text: '实际值新鲜度未知', detail: d.truthSource }
  }
  const text = `实际值截至 ${d.dataAsOf} · 滞后 ${lag} 天`
  if (lag <= 2) return { status: 'ok', text, detail: d.truthSource }
  if (lag <= 14) return { status: 'lag', text, detail: d.truthSource }
  return { status: 'stop', text, detail: d.truthSource }
})

const gbmMissing = computed(() => {
  if (!data.value) return false
  const gbm = data.value.summary.find((s) => s.algo === 'gbm')
  return gbm !== undefined ? gbm.pairs === 0 : false
})

const learMissing = computed(() => {
  if (!data.value) return false
  const lear = data.value.summary.find((s) => s.algo === 'lear')
  return lear !== undefined ? lear.pairs === 0 : false
})

const dropped = computed(() => data.value?.dropped ?? { noActual: 0, backfilled: 0, incompleteDay: 0 })

let loadSeq = 0
let detailSeq = 0

async function load() {
  if (!from.value || !to.value) return
  const seq = ++loadSeq
  loading.value = true
  error.value = ''
  detailSeq++
  detail.value = []
  detailError.value = ''
  detailLoading.value = false
  try {
    // 算法在本地勾选/取消；接口一次返回全部，避免每点一个复选框就重算。
    const res = await fetchAlgoReview({ from: from.value, to: to.value, market: market.value })
    if (seq !== loadSeq) return
    data.value = res
    loadedQuery.value = { from: from.value, to: to.value, market: market.value }
    const dates = data.value.daily.map((d) => d.date).sort()
    if (!detailDate.value || detailDate.value < from.value || detailDate.value > to.value) {
      detailDate.value = dates.length ? dates[dates.length - 1] : ''
    }
    if (detailDate.value) await loadDetail()
    else {
      detail.value = []
      detailError.value = ''
    }
  } catch (e) {
    if (seq !== loadSeq) return
    error.value = e instanceof Error ? e.message : String(e)
    data.value = null
    loadedQuery.value = null
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

async function loadDetail() {
  if (!detailDate.value) return
  const snapshot = loadedQuery.value
  if (!snapshot) return
  const seq = ++detailSeq
  detailLoading.value = true
  detailError.value = ''
  try {
    const res = await fetchAlgoReview({
      from: snapshot.from,
      to: snapshot.to,
      market: snapshot.market,
      date: detailDate.value,
    })
    if (seq !== detailSeq) return
    detail.value = res.detail
  } catch (e) {
    if (seq !== detailSeq) return
    detailError.value = e instanceof Error ? e.message : String(e)
    detail.value = []
  } finally {
    if (seq === detailSeq) detailLoading.value = false
  }
}

function todayInShanghai(): string {
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: 'Asia/Shanghai',
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
  }).formatToParts(new Date())
  const get = (type: string) => parts.find((p) => p.type === type)?.value ?? ''
  return `${get('year')}-${get('month')}-${get('day')}`
}

/** 日历日期 → UTC 日序号，避免浏览器时区和夏令时影响天数计算。 */
function parseDay(value: string): number | null {
  if (!/^\d{4}-\d{2}-\d{2}$/.test(value)) return null
  const [y, m, d] = value.split('-').map(Number)
  const ms = Date.UTC(y, m - 1, d)
  const dt = new Date(ms)
  if (dt.getUTCFullYear() !== y || dt.getUTCMonth() !== m - 1 || dt.getUTCDate() !== d) return null
  return Math.floor(ms / 86_400_000)
}

function validateRunRange(): RunSnapshot | null {
  const f = from.value.trim()
  const t = to.value.trim()
  if (!f || !t) {
    runError.value = '请先选择起止日期'
    return null
  }
  const fd = parseDay(f)
  const td = parseDay(t)
  if (fd === null || td === null) {
    runError.value = '日期无效，请使用 YYYY-MM-DD'
    return null
  }
  if (fd > td) {
    runError.value = '开始日期不能晚于结束日期'
    return null
  }
  const days = td - fd + 1
  if (days > 31) {
    runError.value = `运行区间最多 31 天，当前为 ${days} 天`
    return null
  }
  const today = parseDay(todayInShanghai())
  if (today !== null && td > today) {
    runError.value = '结束日期不能晚于今天（Asia/Shanghai）'
    return null
  }
  runError.value = ''
  return { from: f, to: t, market: market.value, days }
}

function openRunDialog() {
  const snapshot = validateRunRange()
  if (!snapshot) return
  runSnapshot.value = snapshot
  runDialogOpen.value = true
  void nextTick(() => confirmBtnEl.value?.focus())
}

function closeRunDialog() {
  runDialogOpen.value = false
  runSnapshot.value = null
  void nextTick(() => runTriggerEl.value?.focus())
}

function onDialogKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    e.preventDefault()
    closeRunDialog()
    return
  }
  if (e.key !== 'Tab') return
  const root = dialogEl.value
  if (!root) return
  const focusables = Array.from(
    root.querySelectorAll<HTMLElement>(
      'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])',
    ),
  )
  if (!focusables.length) return
  const first = focusables[0]
  const last = focusables[focusables.length - 1]
  if (e.shiftKey && document.activeElement === first) {
    e.preventDefault()
    last.focus()
  } else if (!e.shiftKey && document.activeElement === last) {
    e.preventDefault()
    first.focus()
  }
}

async function confirmRun() {
  const snapshot = runSnapshot.value
  if (!snapshot || running.value) return
  runDialogOpen.value = false
  runSnapshot.value = null
  runMsg.value = ''
  runSkipped.value = []
  runSkippedOpen.value = false
  runRefreshError.value = ''
  runStatus.value = 'running'
  let posted = false
  try {
    const res = await runAlgoReview({ from: snapshot.from, to: snapshot.to, market: snapshot.market })
    const rows = Object.values(res.written).reduce((a, b) => a + b, 0)
    runSkipped.value = res.skipped
    if (rows > 0 && res.skipped.length === 0) {
      runStatus.value = 'success'
      runMsg.value = `已处理 ${res.days} 个目标日，写入 ${rows} 行留痕`
    } else if (rows > 0) {
      runStatus.value = 'warning'
      runMsg.value = `运行结束，写入 ${rows} 行，存在异常，请查看详情`
    } else {
      runStatus.value = 'warning'
      runMsg.value = '运行结束，未写入留痕，请检查异常或配置'
    }
    posted = true
  } catch (e) {
    runStatus.value = 'error'
    runMsg.value = `运行请求失败：${e instanceof Error ? e.message : String(e)}。请求可能已在服务端部分写入，请核对统计后再决定是否重试。`
  }
  if (posted) {
    await load()
    if (error.value) runRefreshError.value = '留痕运行已结束，统计刷新失败'
  }
}

function toggleAlgo(algo: AlgoId) {
  const i = selected.value.indexOf(algo)
  if (i >= 0) {
    if (selected.value.length === 1) {
      toggleHint.value = '至少保留一个算法'
      window.clearTimeout(toggleHintTimer)
      toggleHintTimer = window.setTimeout(() => {
        toggleHint.value = ''
      }, 2500)
      return
    }
    selected.value.splice(i, 1)
  } else {
    selected.value.push(algo)
  }
  toggleHint.value = ''
}

function onPreset(v: string) {
  preset.value = v
  const p = PRESETS.find((x) => x.v === v)
  if (p) applyPreset(p.days)
  void load()
}

/** 逐日 MAE：x = 目标日，series = 每个算法 */
const dailyEl = ref<HTMLElement>()
useECharts(
  dailyEl,
  (): EChartsOption => {
    const dates = Array.from(new Set(visibleDaily.value.map((d) => d.date))).sort()
    return {
      grid: { left: 60, right: 20, top: 36, bottom: 48 },
      tooltip: { trigger: 'axis' },
      legend: { top: 4 },
      xAxis: { type: 'category', data: dates, axisLabel: { fontSize: 10 } },
      yAxis: { type: 'value', name: data.value?.unit ?? '' },
      series: selectedAlgos.value.map((algo) => ({
        name: algo.label,
        type: 'line',
        showSymbol: false,
        connectNulls: false,
        itemStyle: { color: algo.color },
        data: dates.map((d) => visibleDaily.value.find((r) => r.algo === algo.id && r.date === d)?.mae ?? null),
      })),
    }
  },
  [data, selected],
)

/** 24 小时误差画像：跨天按整点聚合的 MAE */
const hourlyEl = ref<HTMLElement>()
useECharts(
  hourlyEl,
  (): EChartsOption => {
    const hours = Array.from({ length: 24 }, (_, h) => h)
    return {
      grid: { left: 60, right: 20, top: 36, bottom: 40 },
      tooltip: { trigger: 'axis' },
      legend: { top: 4 },
      xAxis: {
        type: 'category',
        data: hours.map((h) => `${String(h).padStart(2, '0')}:00`),
        axisLabel: { fontSize: 10 },
      },
      yAxis: { type: 'value', name: data.value?.unit ?? '' },
      series: selectedAlgos.value.map((algo) => ({
        name: algo.label,
        type: 'bar',
        barGap: '10%',
        itemStyle: { color: algo.color },
        data: hours.map((h) => visibleHourly.value.find((r) => r.algo === algo.id && r.hour === h)?.mae ?? null),
      })),
    }
  },
  [data, selected],
)

/** 单日 24 点：实际 vs 各算法预测 */
const detailEl = ref<HTMLElement>()
useECharts(
  detailEl,
  (): EChartsOption => {
    const hours = Array.from({ length: 24 }, (_, h) => h)
    const actual = hours.map((h) => detail.value.find((p) => p.hour === h && p.actual !== null)?.actual ?? null)
    const series: EChartsOption['series'] = [
      {
        name: '实际',
        type: 'line',
        showSymbol: true,
        symbolSize: 5,
        lineStyle: { width: 3 },
        itemStyle: { color: CHART_COLORS.dark },
        data: actual,
      },
    ]
    for (const algo of selectedAlgos.value) {
      series.push({
        name: algo.label,
        type: 'line',
        showSymbol: false,
        connectNulls: false,
        itemStyle: { color: algo.color },
        data: hours.map((h) => visibleDetail.value.find((p) => p.algo === algo.id && p.hour === h)?.predicted ?? null),
      })
    }
    return {
      grid: { left: 60, right: 20, top: 36, bottom: 40 },
      tooltip: { trigger: 'axis' },
      legend: { top: 4 },
      xAxis: {
        type: 'category',
        data: hours.map((h) => `${String(h).padStart(2, '0')}:00`),
        axisLabel: { fontSize: 10 },
      },
      // 不强制从 0 起：单日三条线数值接近，从 0 起会把差异压成一条平线。
      yAxis: { type: 'value', name: data.value?.unit ?? '', scale: true, splitNumber: 4 },
      series,
    }
  },
  [detail, selected, data],
)

function csvCell(v: string | number): string {
  const s = String(v)
  return /[",\n\r]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s
}

function exportCsv() {
  const d = data.value
  const q = loadedQuery.value
  if (!d || !q || exportDisabled.value) return
  const lines: string[] = []
  const algos = selectedAlgos.value.map((a) => `${a.id}(${a.label})`).join('|')
  lines.push(
    ['算法回测', `市场=${q.market === 'ahead' ? '日前' : '实时'}`, `区间=${q.from}~${q.to}`, `单位=${d.unit}`, `算法=${algos}`]
      .map(csvCell)
      .join(','),
  )
  lines.push(['算法', '天数', '配对点', 'MAE', 'RMSE', 'MAPE(%)', 'MAPE剔除', 'Bias', '覆盖率(%)'].map(csvCell).join(','))
  for (const s of visibleSummary.value) {
    lines.push(
      [
        algoLabel(s.algo),
        s.days,
        s.pairs,
        fmt(s.mae),
        fmt(s.rmse),
        fmt(s.mape),
        s.mapeExcluded,
        fmt(s.bias),
        s.coverage === null ? '' : fmt(s.coverage),
      ]
        .map(csvCell)
        .join(','),
    )
  }
  lines.push('')
  lines.push(['目标日', '算法', '配对点', 'MAE', 'MAPE(%)', '覆盖率(%)'].map(csvCell).join(','))
  for (const r of [...visibleDaily.value].sort((a, b) =>
    a.date === b.date ? byAlgoOrder(a.algo, b.algo) : a.date.localeCompare(b.date),
  )) {
    lines.push(
      [r.date, algoLabel(r.algo), r.pairs, fmt(r.mae), fmt(r.mape), r.coverage === null ? '' : fmt(r.coverage)]
        .map(csvCell)
        .join(','),
    )
  }
  const blob = new Blob([`\uFEFF${lines.join('\n')}`], { type: 'text/csv;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `algo-review_${q.from}_${q.to}_${q.market}.csv`
  a.click()
  URL.revokeObjectURL(url)
}

onMounted(() => {
  applyPreset(29)
  void load()
})
</script>

<template>
  <div v-if="error" class="notice error">
    <strong>加载失败</strong><span>　{{ error }}</span>
    <button type="button" @click="load">重试</button>
  </div>

  <p class="lead">
    只统计<strong>留痕</strong>：每天 00:05 写下的当时预测，按算法与实际值配对。不重跑模型，数字不会因为今天换了模型而变。
    融合 = 同一目标时刻 TimesFM 与 GBM 点预测的均值，没有分位带，覆盖率显示「—」。
  </p>

  <div class="grid">
    <PanelBox title="回测条件" :span="12" :foot="false">
      <div class="toolbar">
        <span class="radio-group">
          <button
            v-for="p in PRESETS"
            :key="p.v"
            type="button"
            :class="{ on: preset === p.v }"
            :disabled="running"
            @click="onPreset(p.v)"
          >
            {{ p.t }}
          </button>
        </span>
        <label class="field">
          市场
          <select v-model="market" :disabled="running" @change="load">
            <option value="ahead">日前</option>
            <option value="real">实时</option>
          </select>
        </label>
        <span class="radio-group algos">
          <button
            v-for="a in ALGO_DEFS"
            :key="a.id"
            type="button"
            :class="{ on: selected.includes(a.id) }"
            :aria-pressed="selected.includes(a.id)"
            :title="a.kind === 'derived' ? 'TimesFM 与 GBM 均值' : undefined"
            @click="toggleAlgo(a.id)"
          >
            {{ a.label }}
          </button>
        </span>
        <span v-if="toggleHint" class="muted">{{ toggleHint }}</span>
        <label class="field">起<input v-model="from" type="date" :disabled="running" /></label>
        <span class="muted">→</span>
        <label class="field">止<input v-model="to" type="date" :disabled="running" /></label>
        <span class="spacer" />
        <button class="btn" type="button" :disabled="exportDisabled || running" :title="exportHint" @click="exportCsv">导出 CSV</button>
        <span v-if="exportHint" class="muted">{{ exportHint }}</span>
        <button class="btn primary" type="button" :disabled="loading || running" @click="load">
          {{ loading ? '计算中…' : '查询' }}
        </button>
      </div>

      <div class="warn">
        <strong>口径</strong>
        <span>
          预测 = <code>gd_price_forecast</code> 的 <code>grain=hour</code> 留痕；实际 =
          <code>gd_home_24h</code> 的日前/实时价。只保留「生成日 ≤ 目标日」的当时预测，事后回填的点剔除。
        </span>
      </div>

      <div class="fresh" :class="freshness.status">
        <span class="dot" />
        <strong>{{ freshness.text }}</strong>
        <span v-if="freshness.detail" class="muted">{{ freshness.detail }}</span>
      </div>

      <div v-if="data" class="dropped">
        剔除：
        <span>实际值缺失 {{ dropped.noActual }} 点</span>
        <span>事后回填 {{ dropped.backfilled }} 点</span>
        <span>不足 24 点整日弃用 {{ dropped.incompleteDay }} 组</span>
      </div>
      <div v-if="gbmMissing" class="hint">
        GBM 还没有留痕：线上 lems 未配置 <code>PRICE_GBM_BASE_URL</code>（或 <code>price_gbm.base_url</code>），每日任务只写了 TimesFM。
      </div>
      <div v-if="learMissing" class="hint">
        LEAR 还没有留痕：线上 lems 未配置 <code>PRICE_LEAR_BASE_URL</code>（或 <code>price_lear.base_url</code>），每日任务只写了其他算法。
      </div>
    </PanelBox>

    <PanelBox title="生成预测留痕" :span="12" :foot="false">
      <p class="run-desc">
        按所选市场和日期执行 TimesFM、GBM、LEAR，并写入预测留痕。融合由 TimesFM 与 GBM 的结果计算；上方算法勾选仅控制展示。
      </p>
      <p class="run-desc muted">
        历史日运行属于按目标日锚点回放：本次生成的历史预测不等同于历史当天已保存的预测；统计仍按既有留痕规则剔除事后回填。
      </p>
      <div class="toolbar">
        <button ref="runTriggerEl" class="btn" type="button" :disabled="running || loading" @click="openRunDialog">
          {{ running ? '运行中…' : '运行预测' }}
        </button>
        <span v-if="running" class="muted">运行中，请稍候</span>
        <span v-if="runError" class="run-error">{{ runError }}</span>
      </div>
      <div
        v-if="runMsg"
        class="run-msg"
        :class="runStatus"
        :role="runStatus === 'error' ? 'alert' : 'status'"
        :aria-live="runStatus === 'error' ? 'assertive' : 'polite'"
      >
        <span class="run-msg-icon" aria-hidden="true">{{ runStatus === 'success' ? '✓' : runStatus === 'warning' ? '!' : '×' }}</span>
        <span>{{ runMsg }}</span>
      </div>
      <div v-if="runRefreshError" class="run-refresh-error" role="status">{{ runRefreshError }}</div>
      <template v-if="runSkipped.length">
        <ul class="run-skip">
          <li v-for="(m, i) in visibleSkipped" :key="i">{{ m }}</li>
        </ul>
        <button v-if="runSkipped.length > 8" class="btn link" type="button" @click="runSkippedOpen = !runSkippedOpen">
          {{ runSkippedOpen ? '收起' : `展开其余 ${runSkipped.length - 8} 条` }}
        </button>
      </template>
    </PanelBox>

    <PanelBox title="算法对比" :span="12" :foot="`真值：${data?.truthSource ?? '官网主页 24 点分时'}；MAPE 仅统计 |实际| ≥ 1 元/MWh 的点`">
      <div v-if="loading" class="empty">加载中…</div>
      <div v-else-if="!data || !hasVisiblePairs" class="empty">
        <div class="empty-title">当前所选算法没有可配对的留痕</div>
        <div>留痕从每日任务启用后开始积累；换一个更大的区间、勾选其他算法，或确认每日任务是否在跑。</div>
      </div>
      <table v-else class="summary">
        <thead>
          <tr>
            <th>算法</th>
            <th class="num">有效天数</th>
            <th class="num">配对点</th>
            <th class="num">MAE</th>
            <th class="num">RMSE</th>
            <th class="num">MAPE</th>
            <th class="num">覆盖率</th>
            <th class="num">Bias</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="s in visibleSummary" :key="s.algo" :class="{ dim: s.pairs === 0 }">
            <td>
              <span class="swatch" :style="{ background: algoColor(s.algo) }" />
              {{ algoLabel(s.algo) }}
              <span
                v-if="bestMae !== null && s.pairs > 0 && Number.isFinite(s.mae) && s.mae === bestMae"
                class="tag best"
              >MAE 最低</span>
              <span v-if="s.pairs === 0" class="tag">无留痕</span>
            </td>
            <td class="num">{{ s.days }}</td>
            <td class="num">{{ s.pairs }}</td>
            <td class="num strong">{{ fmt(s.mae) }}</td>
            <td class="num">{{ fmt(s.rmse) }}</td>
            <td class="num">{{ fmt(s.mape) }}%</td>
            <td class="num">{{ pct(s.coverage) }}</td>
            <td class="num">{{ fmt(s.bias) }}</td>
          </tr>
        </tbody>
      </table>
    </PanelBox>

    <PanelBox title="逐日 MAE" :span="6" :foot="false">
      <div v-if="data && !visibleDaily.length" class="chart-hint">当前所选算法没有逐日数据</div>
      <div ref="dailyEl" class="chart" />
    </PanelBox>

    <PanelBox title="24 小时误差画像（MAE）" :span="6" :foot="false">
      <div v-if="data && !visibleHourly.length" class="chart-hint">当前所选算法没有小时数据</div>
      <div ref="hourlyEl" class="chart" />
    </PanelBox>

    <PanelBox title="单日明细 · 预测 vs 实际" :span="12" :foot="false">
      <div class="toolbar">
        <label class="field">
          目标日
          <input v-model="detailDate" type="date" :min="from" :max="to" @change="loadDetail" />
        </label>
        <span v-if="detailLoading" class="muted">加载中…</span>
        <span v-if="detailError" class="muted error-text">{{ detailError }}</span>
        <span class="spacer" />
        <span class="muted">图上的每条线是各算法的 24 点预测，深色为实际值</span>
      </div>
      <div v-if="detail.length && !visibleDetail.length" class="chart-hint">当前所选算法在该日没有预测数据</div>
      <div ref="detailEl" class="chart" />
    </PanelBox>
  </div>

  <Teleport to="body">
    <div v-if="runDialogOpen" class="dialog-backdrop" @click.self="closeRunDialog">
      <div
        ref="dialogEl"
        class="dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby="run-dialog-title"
        @keydown="onDialogKeydown"
      >
        <h3 id="run-dialog-title" class="dialog-title">确认生成预测留痕</h3>
        <dl class="dialog-facts">
          <div>
            <dt>市场</dt>
            <dd>{{ runSnapshot?.market === 'ahead' ? '日前' : '实时' }}</dd>
          </div>
          <div>
            <dt>日期</dt>
            <dd>{{ runSnapshot?.from }} ~ {{ runSnapshot?.to }}（{{ runSnapshot?.days }} 天）</dd>
          </div>
          <div>
            <dt>运行算法</dt>
            <dd>TimesFM、GBM、LEAR（融合不单独运行）</dd>
          </div>
        </dl>
        <p class="dialog-note">
          将按上述条件写入预测留痕。历史日运行是按目标日锚点回放，不等同于历史当天已保存的预测，统计仍会剔除事后回填。
        </p>
        <div class="dialog-actions">
          <button class="btn" type="button" @click="closeRunDialog">取消</button>
          <button ref="confirmBtnEl" class="btn primary" type="button" @click="confirmRun">确认运行</button>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.grid { display: grid; grid-template-columns: repeat(12, 1fr); gap: var(--s4); }
.lead {
  margin: 0 0 var(--s4);
  padding: var(--s2) var(--s4);
  border-left: 3px solid var(--brand);
  border-radius: var(--r-sm);
  background: var(--bg-2);
  color: var(--text-2);
  font-size: var(--fs-13);
}
.notice {
  display: flex;
  align-items: center;
  gap: var(--s3);
  margin-bottom: var(--s4);
  padding: var(--s3) var(--s4);
  border-left: 3px solid var(--red);
  border-radius: var(--r-sm);
  background: var(--red-soft);
  color: var(--red-ink);
  font-size: var(--fs-13);
}
.notice button {
  margin-left: auto;
  padding: 0 var(--s2);
  border: 0;
  border-radius: var(--r-sm);
  background: var(--red);
  color: #fff;
  font: inherit;
  font-size: var(--fs-12);
  cursor: pointer;
}
.toolbar { display: flex; align-items: center; gap: var(--s3); flex-wrap: wrap; }
.spacer { flex: 1; }
.radio-group { display: inline-flex; padding: 2px; border-radius: var(--r-sm); background: var(--bg-3); flex-wrap: wrap; }
.radio-group button {
  padding: var(--s1) var(--s3);
  border: 0;
  border-radius: var(--r-xs);
  background: transparent;
  color: var(--text-2);
  font: inherit;
  font-size: var(--fs-13);
  cursor: pointer;
}
.radio-group button.on { background: var(--bg-2); color: var(--brand-ink); font-weight: 600; }
.radio-group button:disabled { opacity: 0.5; cursor: default; }
.field { display: inline-flex; align-items: center; gap: var(--s2); font-size: var(--fs-13); color: var(--text-3); }
.field input,
.field select {
  padding: var(--s1) var(--s2);
  border: 1px solid var(--border);
  border-radius: var(--r-sm);
  background: var(--bg-2);
  color: var(--text-1);
  font: inherit;
  font-size: var(--fs-13);
}
.warn {
  display: flex;
  align-items: flex-start;
  gap: var(--s2);
  flex-wrap: wrap;
  margin-top: var(--s3);
  padding: var(--s2) var(--s3);
  border-left: 3px solid var(--brand);
  border-radius: var(--r-sm);
  background: var(--brand-soft);
  color: var(--brand-ink);
  font-size: var(--fs-12);
}
.fresh {
  display: flex;
  align-items: center;
  gap: var(--s2);
  flex-wrap: wrap;
  margin-top: var(--s3);
  padding: var(--s2) var(--s3);
  border-left: 3px solid var(--border);
  border-radius: var(--r-sm);
  background: var(--bg-3);
  color: var(--text-2);
  font-size: var(--fs-12);
}
.fresh .dot { width: 8px; height: 8px; border-radius: 50%; background: var(--text-3); flex: 0 0 auto; }
.fresh.ok { border-left-color: var(--green); background: var(--green-soft); color: var(--green-ink); }
.fresh.ok .dot { background: var(--green); }
.fresh.lag { border-left-color: var(--gold); background: var(--brand-soft); color: var(--brand-ink); }
.fresh.lag .dot { background: var(--gold); }
.fresh.stop { border-left-color: var(--red); background: var(--red-soft); color: var(--red-ink); }
.fresh.stop .dot { background: var(--red); }
.fresh.error { border-left-color: var(--red); background: var(--red-soft); color: var(--red-ink); }
.fresh.error .dot { background: var(--red); }
.dropped {
  display: flex;
  gap: var(--s4);
  flex-wrap: wrap;
  margin-top: var(--s2);
  color: var(--text-3);
  font-size: var(--fs-12);
}
.hint {
  margin-top: var(--s2);
  padding: var(--s2) var(--s3);
  border-left: 3px solid var(--gold);
  border-radius: var(--r-sm);
  background: var(--brand-soft);
  color: var(--brand-ink);
  font-size: var(--fs-12);
}
.run-msg {
  display: flex;
  align-items: flex-start;
  gap: var(--s2);
  margin-top: var(--s2);
  padding: var(--s2) var(--s3);
  border-radius: var(--r-sm);
  font-size: var(--fs-12);
  line-height: 1.5;
}
.run-msg.success { background: var(--green-soft); color: var(--green-ink); }
.run-msg.warning { background: var(--brand-soft); color: var(--brand-ink); }
.run-msg.error { background: var(--red-soft); color: var(--red-ink); }
.run-msg-icon { flex: 0 0 auto; font-weight: 600; }
.run-refresh-error { margin-top: var(--s2); color: var(--red-ink); font-size: var(--fs-12); }
.run-skip { margin: var(--s1) 0 0; padding-left: var(--s4); color: var(--red-ink); font-size: var(--fs-12); }
.run-desc { margin: 0 0 var(--s2); color: var(--text-2); font-size: var(--fs-13); line-height: 1.6; }
.run-error { color: var(--red-ink); font-size: var(--fs-12); }
.dialog-backdrop {
  position: fixed;
  inset: 0;
  z-index: 1000;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: var(--s4);
  background: rgb(0 0 0 / 45%);
}
.dialog {
  width: min(480px, 100%);
  padding: var(--s5);
  border-radius: var(--r-md);
  background: var(--bg-2);
  box-shadow: 0 12px 32px rgb(0 0 0 / 24%);
}
.dialog-title { margin: 0 0 var(--s4); font-size: var(--fs-16); color: var(--text-1); }
.dialog-facts { display: grid; gap: var(--s2); margin: 0 0 var(--s3); }
.dialog-facts div { display: flex; gap: var(--s3); }
.dialog-facts dt { flex: 0 0 5em; color: var(--text-3); }
.dialog-facts dd { margin: 0; color: var(--text-1); }
.dialog-note { margin: 0 0 var(--s4); color: var(--text-3); font-size: var(--fs-12); line-height: 1.6; }
.dialog-actions { display: flex; justify-content: flex-end; gap: var(--s2); }
.summary { width: 100%; border-collapse: collapse; font-size: var(--fs-13); }
.summary th,
.summary td { padding: var(--s2) var(--s3); border-bottom: 1px solid var(--divider); text-align: left; }
.summary th { color: var(--text-3); font-weight: 500; font-size: var(--fs-12); background: var(--bg-3); }
.summary .num { text-align: right; font-variant-numeric: tabular-nums; }
.summary .strong { font-weight: 600; color: var(--text-1); }
.summary tr.dim { opacity: 0.55; }
.swatch { display: inline-block; width: 8px; height: 8px; margin-right: var(--s2); border-radius: 50%; }
.tag {
  margin-left: var(--s2);
  padding: 0 var(--s2);
  border-radius: var(--r-pill);
  background: var(--gray-soft);
  color: var(--gray-ink);
  font-size: var(--fs-12);
  white-space: nowrap;
}
.tag.best { background: var(--green-soft); color: var(--green-ink); }
.chart { height: 320px; }
.chart-hint { margin-bottom: var(--s2); color: var(--text-3); font-size: var(--fs-12); }
.empty {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: var(--s2);
  padding: var(--s5);
  color: var(--text-3);
  font-size: var(--fs-13);
  text-align: center;
}
.empty-title { font-size: var(--fs-16); font-weight: 600; color: var(--text-2); }
.muted { color: var(--text-3); font-size: var(--fs-12); font-weight: 400; }
.error-text { color: var(--red-ink); }
.btn {
  padding: var(--s1) var(--s4);
  border: 0;
  border-radius: var(--r-sm);
  background: var(--bg-3);
  color: var(--text-2);
  font: inherit;
  font-size: var(--fs-13);
  cursor: pointer;
}
.btn:disabled { opacity: 0.5; cursor: default; }
.btn.link { padding: 0; background: transparent; color: var(--brand-ink); text-decoration: underline; }
.btn.primary { background: var(--brand-btn); color: #fff; }
.btn.primary:hover:not(:disabled) { background: var(--brand-btn-h); }
code { padding: 0 var(--s1); border-radius: var(--r-xs); background: var(--bg-3); }
@media (max-width: 1280px) {
  .grid :deep(.panel) { grid-column: span 12 !important; }
}
</style>
