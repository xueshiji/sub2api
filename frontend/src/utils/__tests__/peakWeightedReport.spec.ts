import { describe, it, expect } from 'vitest'
import { buildPeakWeightedReportHtml, peakWeightedReportFilename } from '../peakWeightedReport'

const items = [
  {
    user_id: 1, user_label: 'zhangsan', weighted_tokens: 458590000, total_tokens: 416170000,
    cache_read_tokens: 160000000, input_tokens: 140000000, output_tokens: 116170000, requests: 2831,
  },
  {
    user_id: 2, user_label: '李四 <x@q.com>', weighted_tokens: 500000000, total_tokens: 77340000,
    cache_read_tokens: 30000000, input_tokens: 25340000, output_tokens: 22000000, requests: 569,
  },
]

const modelDetails = [
  {
    user_id: 1, model: 'glm-5.3-flash', in_peak: true, in_promo: true,
    cache_read_tokens: 20000000, input_tokens: 10000000, output_tokens: 10000000,
  },
  {
    user_id: 1, model: 'glm-5.3-flash', in_peak: false, in_promo: true,
    cache_read_tokens: 10000000, input_tokens: 10000000, output_tokens: 5000000,
  },
  {
    user_id: 1, model: 'glm-5.4', in_peak: true, in_promo: false,
    cache_read_tokens: 10000000, input_tokens: 20000000, output_tokens: 10000000,
  },
  {
    user_id: 1, model: 'glm-5.4', in_peak: false, in_promo: false,
    cache_read_tokens: 20000000, input_tokens: 20000000, output_tokens: 20000000,
  },
  {
    user_id: 1, model: 'glm-5.3', in_peak: false, in_promo: false,
    cache_read_tokens: 100000000, input_tokens: 80000000, output_tokens: 71170000,
  },
  {
    user_id: 2, model: 'glm-5.3', in_peak: true, in_promo: false,
    cache_read_tokens: 2000000, input_tokens: 10000000, output_tokens: 4000000,
  },
  {
    user_id: 2, model: 'glm-5.3', in_peak: false, in_promo: false,
    cache_read_tokens: 28000000, input_tokens: 15340000, output_tokens: 18000000,
  },
  {
    user_id: 2, model: 'glm-4.7', in_peak: false, in_promo: false,
    cache_read_tokens: 50000000, input_tokens: 50000000, output_tokens: 50000000,
  },
]

const opts = { startDate: '2026-08-01', endDate: '2026-08-07', timezone: 'Asia/Shanghai' }

describe('buildPeakWeightedReportHtml', () => {
  it('内嵌可解析的数据载荷且包含主要区块', () => {
    const html = buildPeakWeightedReportHtml(items, modelDetails, opts)
    const m = html.match(/var REPORT = (\{[\s\S]*?\});\n/)
    expect(m).not.toBeNull()
    const payload = JSON.parse(m![1])
    expect(payload.rows).toHaveLength(2)
    expect(payload.rows[0]).toEqual({
      user_id: 1, label: 'zhangsan', original: 416170000, request_count: 2831,
    })
    expect(payload.model_details).toHaveLength(8)
    expect(payload.model_details[0]).toEqual({
      user_id: 1, model: 'glm-5.3-flash', in_peak: true, in_promo: true,
      cache_read: 20000000, input: 10000000, output: 10000000,
    })
    expect(payload.range).toEqual({ start: '2026-08-01', end: '2026-08-07' })
    expect(payload.timezone).toBe('Asia/Shanghai')
    for (const id of ['kpiGrid', 'insightGrid', 'podium', 'chartTop15', 'chartCompare', 'chartPie', 'chartCtx', 'ctxKpiGrid', 'tableHead', 'tableBody']) {
      expect(html).toContain(`id="${id}"`)
    }
  })

  it('注入各模型官方抵扣系数且头部标注非高峰 50% 规则', () => {
    const html = buildPeakWeightedReportHtml(items, modelDetails, opts)
    expect(html).not.toContain('DEFAULT_PRICE')
    expect(html).toContain('"glm-5.4":{"input":4.6,"cacheRead":1.1,"output":16}')
    expect(html).toContain('"glm-5.3":{"input":6.9,"cacheRead":1.7,"output":24}')
    expect(html).toContain('"glm-5.3-flash":{"input":2.3,"cacheRead":0.56,"output":8}')
    expect(html).toContain('var OFFPEAK_DISCOUNT = 0.5')
    expect(html).toContain('var PROMO_DISCOUNT = 0.5')
    expect(html).toContain('var WEEKLY_QUOTA = 155000')
    expect(html).toContain('GLM-5.4 4.6/1.1/16 · GLM-5.3 6.9/1.7/24 · GLM-5.3-Flash 2.3/0.56/8')
    expect(html).toContain('非高峰 50%')
    expect(html).toContain('GLM-5.3-Flash 11/24–12/24 限时 5 折')
    expect(html).toContain("var sortKey = 'quota_pct'")
    expect(html).toContain('Top 15 用户 · 消耗积分')
    expect(html).toContain('高峰 vs 非高峰 积分对比')
    expect(html).toContain('周额度消耗占比分布')
    expect(html).toContain('非高峰积分总计')
    expect(html).toContain('高峰积分总计')
    expect(html).not.toContain('分组倍率')
    expect(html).not.toContain('加权 Tokens')
    expect(html).not.toContain('加权 Token')
  })

  it('在 DOM 中执行内嵌脚本后按官方系数与非高峰 50% 折算渲染积分并忽略白名单外模型', () => {
    const html = buildPeakWeightedReportHtml(items, modelDetails, opts)
    document.body.innerHTML = html.match(/<body>\n([\s\S]*?)\n<script>/)![1]
    const script = html.match(/<script>\n([\s\S]*?)<\/script>/)![1]
    // Chart.js 走 CDN，测试环境不加载，脚本内有 typeof Chart 守卫
    eval(script)

    // 三行复合表头：仅展开白名单模型并按总量降序（glm-5.3 328.5M > glm-5.4 100M > glm-5.3-flash 65M），glm-4.7 不渲染
    const head = document.getElementById('tableHead')!.innerHTML
    expect(head).toContain('<th colspan="6" class="group group-model">glm-5.3</th>')
    expect(head).toContain('<th colspan="6" class="group group-model">glm-5.4</th>')
    expect(head).toContain('<th colspan="6" class="group group-model">glm-5.3-flash</th>')
    expect(head).not.toContain('glm-4.7')
    expect(head).toContain('<th colspan="3" class="group group-offpeak">非高峰</th>')
    expect(head).toContain('<th colspan="3" class="group group-peak">高峰</th>')
    expect(head).toContain('<th data-key="mk_2_peak_cache_read" class="sub sub-peak">缓存 <span class="sort-icon"></span></th>')
    expect(head).toContain('<th rowspan="3" data-key="quota_pct" class="sorted">周额度 <span class="sort-icon">▼</span></th>')

    const rows = document.querySelectorAll('#tableBody tr')
    expect(rows).toHaveLength(2)
    // zhangsan：glm-5.3-flash(高峰 5710 + 非高峰 1715) + glm-5.4(高峰 26300 + 非高峰 21700) + glm-5.3(非高峰 121504) = 176929，÷155000 = 114.1%
    expect(rows[0].innerHTML).toContain('zhangsan')
    expect(rows[0].innerHTML).toContain('114.1%')
    // 李四（glm-4.7 忽略）：glm-5.3 高峰 16840 + 非高峰 29272.3 = 46112.3；zhangsan 占比 176929 / 223041.3 = 79.33%
    expect(rows[0].innerHTML).toContain('79.33%')
    // 李四无 glm-5.4 / glm-5.3-flash 用量，对应列显示占位符
    expect(rows[1].innerHTML).toContain('—')
    expect(document.getElementById('chipHeavy')!.textContent).toBe('重度用户 (≥25% 周额度)')

    // KPI：总积分 223041（折合 1.44 个周额度）；非高峰 174191；高峰 48850
    const kpiHtml = document.getElementById('kpiGrid')!.innerHTML
    expect(kpiHtml).toContain('周额度消耗总计')
    expect(kpiHtml).toContain('223,041')
    expect(kpiHtml).toContain('1.44')
    expect(kpiHtml).toContain('48,850')
    expect(kpiHtml).toContain('174,191')
    // 领奖台按积分排名：zhangsan 176,929 积分居首，占比 79.3%
    const podium = document.getElementById('podium')!.innerHTML
    expect(podium).toContain('176,929')
    expect(podium).toContain('79.3%')
    // 洞察卡高峰积分占比：48850 / 223041.3 = 21.9%
    const insight = document.getElementById('insightGrid')!.innerHTML
    expect(insight).toContain('高峰积分占比')
    expect(insight).toContain('21.9%')
  })

  it('多用户共享同一模型时累计全量 token 排列表头顺序且不区分模型大小写', () => {
    const sharedItems = [
      { user_id: 1, user_label: 'u1', weighted_tokens: 5000000, total_tokens: 10000000, cache_read_tokens: 0, input_tokens: 10000000, output_tokens: 0, requests: 1 },
      { user_id: 2, user_label: 'u2', weighted_tokens: 3000000, total_tokens: 6000000, cache_read_tokens: 0, input_tokens: 6000000, output_tokens: 0, requests: 1 },
    ]
    const sharedDetails = [
      { user_id: 1, model: 'GLM-5.4', in_peak: false, cache_read_tokens: 0, input_tokens: 8000000, output_tokens: 0 },
      { user_id: 1, model: 'glm-5.3', in_peak: false, cache_read_tokens: 0, input_tokens: 2000000, output_tokens: 0 },
      { user_id: 2, model: 'GLM-5.4', in_peak: false, cache_read_tokens: 0, input_tokens: 1000000, output_tokens: 0 },
      { user_id: 2, model: 'glm-5.3', in_peak: false, cache_read_tokens: 0, input_tokens: 5000000, output_tokens: 0 },
    ]
    const html = buildPeakWeightedReportHtml(sharedItems, sharedDetails, opts)
    document.body.innerHTML = html.match(/<body>\n([\s\S]*?)\n<script>/)![1]
    eval(html.match(/<script>\n([\s\S]*?)<\/script>/)![1])

    // GLM-5.4 合计 9M > glm-5.3 合计 7M，表头中 GLM-5.4 应排在 glm-5.3 之前
    const head = document.getElementById('tableHead')!.innerHTML
    expect(head.indexOf('>GLM-5.4<')).toBeLessThan(head.indexOf('>glm-5.3<'))
    // 非高峰 50%：u1 = (800*4.6 + 200*6.9)*0.5 = 2530，u2 = (100*4.6 + 500*6.9)*0.5 = 1955，合计 4485
    expect(document.getElementById('kpiGrid')!.innerHTML).toContain('4,485')
  })

  it('GLM-5.3-Flash 跨活动期时合并明细列并分别按活动 5 折与原系数计分', () => {
    const promoItems = [
      { user_id: 1, user_label: 'u1', weighted_tokens: 15000000, total_tokens: 20000000, cache_read_tokens: 0, input_tokens: 20000000, output_tokens: 0, requests: 4 },
    ]
    const promoDetails = [
      // 活动期内高峰：10M input -> 1000 * 2.3 * 0.5 = 1150
      { user_id: 1, model: 'glm-5.3-flash', in_peak: true, in_promo: true, cache_read_tokens: 0, input_tokens: 10000000, output_tokens: 0 },
      // 活动期外高峰：10M input -> 1000 * 2.3 = 2300
      { user_id: 1, model: 'glm-5.3-flash', in_peak: true, in_promo: false, cache_read_tokens: 0, input_tokens: 10000000, output_tokens: 0 },
      // 活动期内非高峰：10M input -> 1000 * 2.3 * 0.5 * 0.5 = 575
      { user_id: 1, model: 'glm-5.3-flash', in_peak: false, in_promo: true, cache_read_tokens: 0, input_tokens: 10000000, output_tokens: 0 },
      // 活动期外非高峰：10M input -> 1000 * 2.3 * 0.5 = 1150
      { user_id: 1, model: 'glm-5.3-flash', in_peak: false, in_promo: false, cache_read_tokens: 0, input_tokens: 10000000, output_tokens: 0 },
    ]
    const html = buildPeakWeightedReportHtml(promoItems, promoDetails, opts)
    document.body.innerHTML = html.match(/<body>\n([\s\S]*?)\n<script>/)![1]
    eval(html.match(/<script>\n([\s\S]*?)<\/script>/)![1])

    // 同一模型只展开一列，高峰/非高峰原始量各自合并为 20M
    const head = document.getElementById('tableHead')!.innerHTML
    expect(head.match(/class="group group-model">glm-5\.3-flash<\/th>/g)).toHaveLength(1)
    const rowHtml = document.querySelector('#tableBody tr')!.innerHTML
    expect(rowHtml).toContain('>20<')
    // 总积分 = 1150 + 2300 + 575 + 1150 = 5175（高峰 3450，非高峰 1725）
    const kpiHtml = document.getElementById('kpiGrid')!.innerHTML
    expect(kpiHtml).toContain('5,175')
    expect(kpiHtml).toContain('3,450')
    expect(kpiHtml).toContain('1,725')
  })

  it('用户标签中的 HTML 字符被转义', () => {
    const html = buildPeakWeightedReportHtml(items, modelDetails, opts)
    expect(html).not.toContain('<x@q.com>')
    expect(html).toContain('&lt;x@q.com&gt;')
  })

  it('传入分组名时标题带分组后缀，分组名转义；未传时标题不含后缀', () => {
    const withGroup = buildPeakWeightedReportHtml(items, modelDetails, { ...opts, groupName: '旗舰<组>' })
    expect(withGroup).toContain('<title>积分使用统计报告 · 旗舰&lt;组&gt;</title>')
    expect(withGroup).toContain('<h1>积分使用统计报告 · 旗舰&lt;组&gt;</h1>')
    const withoutGroup = buildPeakWeightedReportHtml(items, modelDetails, opts)
    expect(withoutGroup).toContain('<title>积分使用统计报告</title>')
    expect(withoutGroup).toContain('<h1>积分使用统计报告</h1>')
  })

  it('带小时的时间范围原样透传且展示时去掉分隔符 T', () => {
    const html = buildPeakWeightedReportHtml(items, modelDetails, { startDate: '2026-08-21T10:00', endDate: '2026-08-27T23:00', timezone: 'Asia/Shanghai' })
    const m = html.match(/var REPORT = (\{[\s\S]*?\});\n/)
    expect(m).not.toBeNull()
    expect(JSON.parse(m![1]).range).toEqual({ start: '2026-08-21T10:00', end: '2026-08-27T23:00' })
    expect(html).toContain("String(REPORT.range.start).replace('T', ' ') + ' — ' + String(REPORT.range.end).replace('T', ' ')")
  })
})

describe('peakWeightedReportFilename', () => {
  it('文件名包含起止日期', () => {
    expect(peakWeightedReportFilename('2026-08-01', '2026-08-07')).toBe('积分使用统计报告_2026-08-01_to_2026-08-07.html')
  })

  it('带小时的文件名不含冒号和分隔符 T', () => {
    expect(peakWeightedReportFilename('2026-08-21T10:00', '2026-08-27T23:00')).toBe('积分使用统计报告_2026-08-21_1000_to_2026-08-27_2300.html')
  })

  it('传入分组名时文件名包含分组名，非法字符替换为下划线', () => {
    expect(peakWeightedReportFilename('2026-08-01', '2026-08-07', '旗舰组')).toBe('积分使用统计报告_旗舰组_2026-08-01_to_2026-08-07.html')
    expect(peakWeightedReportFilename('2026-08-01', '2026-08-07', 'a/b:c')).toBe('积分使用统计报告_a_b_c_2026-08-01_to_2026-08-07.html')
  })
})
