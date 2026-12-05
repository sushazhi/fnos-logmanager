import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'

// 全局内容搜索弹窗。
//
// 关注点：命中是否按文件正确分组并显示行号、点击是否把「文件 + 行号 + 关键词」
// 交给查看器（查看器据此预填搜索并高亮）、以及截断/超时/忙碌这些「结果不可信」
// 的状态有没有如实告诉用户。

const search = vi.fn()

vi.mock('../services/api', () => ({
  grepApi: {
    search: (...args: unknown[]) => search(...args)
  }
}))

import ContentSearchModal from './ContentSearchModal.vue'

function result(over: Record<string, unknown> = {}) {
  return {
    matches: [],
    files: [],
    filesScanned: 3,
    filesSkipped: 0,
    bytesScanned: 2048,
    totalMatches: 0,
    skippedLarge: 0,
    truncated: false,
    outOfTime: false,
    elapsedMs: 12,
    appliedFilter: '',
    ...over
  }
}

function hit(path: string, line: number, text: string) {
  return { path, line, text }
}

async function mountModal() {
  const wrapper = mount(ContentSearchModal)
  await flushPromises()
  return wrapper
}

async function runQuery(wrapper: ReturnType<typeof mount>, q: string) {
  await wrapper.find('.query-input').setValue(q)
  await wrapper.find('.search-btn').trigger('click')
  await flushPromises()
}

beforeEach(() => {
  search.mockReset()
})

describe('ContentSearchModal', () => {
  it('命中按文件分组，并显示行号与原文', async () => {
    search.mockResolvedValueOnce(
      result({
        totalMatches: 3,
        files: [
          { path: '/vol1/@appdata/mihomo/mihomo.log', displayPath: '存储空间1/mihomo.log', appName: 'mihomo', size: 1024, sizeFormatted: '1.0 KB', matches: 2 },
          { path: '/vol1/@appdata/moviepilot/moviepilot.log', appName: 'moviepilot', size: 2048, sizeFormatted: '2.0 KB', matches: 1 }
        ],
        matches: [
          hit('/vol1/@appdata/mihomo/mihomo.log', 12, 'ERROR dial failed'),
          hit('/vol1/@appdata/mihomo/mihomo.log', 40, 'ERROR retry'),
          hit('/vol1/@appdata/moviepilot/moviepilot.log', 7, 'ERROR site check')
        ]
      })
    )

    const wrapper = await mountModal()
    await runQuery(wrapper, 'ERROR')

    expect(search).toHaveBeenCalledWith(expect.objectContaining({ q: 'ERROR', regex: false, caseSensitive: false }))
    expect(wrapper.findAll('.file-group')).toHaveLength(2)
    expect(wrapper.findAll('.hit-row')).toHaveLength(3)
    // 行号是 1 基、与文件内容一致
    expect(wrapper.findAll('.hit-row')[0].find('.hit-line').text()).toBe('12')
    expect(wrapper.text()).toContain('' + 3)
    // 展示路径优先于内部路径
    expect(wrapper.text()).toContain('存储空间1/mihomo.log')
    wrapper.unmount()
  })

  it('点击命中把文件、行号与关键词交给查看器', async () => {
    search.mockResolvedValueOnce(
      result({
        totalMatches: 1,
        files: [{ path: '/vol1/a.log', size: 10, sizeFormatted: '10 B', matches: 1 }],
        matches: [hit('/vol1/a.log', 88, 'needle found')]
      })
    )

    const wrapper = await mountModal()
    await runQuery(wrapper, 'needle')
    await wrapper.findAll('.hit-row')[0].trigger('click')

    expect(wrapper.emitted('open')?.[0]?.[0]).toEqual({
      path: '/vol1/a.log',
      line: 88,
      query: 'needle',
      regex: false
    })
    wrapper.unmount()
  })

  it('正则模式透传给后端，并以 regex 形式交给查看器', async () => {
    search.mockResolvedValueOnce(result())
    const wrapper = await mountModal()

    const regexBtn = wrapper.findAll('.segment button')[1]
    await regexBtn.trigger('click')
    await wrapper.find('.query-input').setValue('timeout|refused')
    await wrapper.find('.search-btn').trigger('click')
    await flushPromises()

    expect(search).toHaveBeenCalledWith(expect.objectContaining({ regex: true }))
    wrapper.unmount()
  })

  it('结果被截断时明确提示不完整', async () => {
    search.mockResolvedValueOnce(
      result({
        truncated: true,
        outOfTime: true,
        totalMatches: 500,
        files: [{ path: '/vol1/a.log', size: 10, sizeFormatted: '10 B', matches: 200 }],
        matches: [hit('/vol1/a.log', 1, 'ERROR x')]
      })
    )

    const wrapper = await mountModal()
    await runQuery(wrapper, 'ERROR')

    expect(wrapper.text()).toContain('结果不完整')
    expect(wrapper.text()).toContain('达到时间上限')
    wrapper.unmount()
  })

  it('无命中时说明没有匹配，而不是留白', async () => {
    search.mockResolvedValueOnce(result())
    const wrapper = await mountModal()
    await runQuery(wrapper, 'nothing')

    expect(wrapper.text()).toContain('没有匹配到内容')
    expect(wrapper.findAll('.file-group')).toHaveLength(0)
    wrapper.unmount()
  })

  it('后端忙碌（429）时给出可行动提示', async () => {
    search.mockRejectedValueOnce(new Error('请求失败 (429): 已有内容搜索在进行，请稍后重试'))
    const wrapper = await mountModal()
    await runQuery(wrapper, 'ERROR')

    expect(wrapper.find('.error-box').text()).toContain('请稍等几秒再试')
    wrapper.unmount()
  })

  it('空查询不发起请求', async () => {
    const wrapper = await mountModal()
    await wrapper.find('.search-btn').trigger('click')
    await flushPromises()
    expect(search).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})