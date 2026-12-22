/**
 * 登录页产品术语（V4.1.0 步骤 0.3，源码级断言）。
 *
 * 登录页是未授权用户的第一入口，品牌与示例文案必须与主方案 1.2/2.3 一致，
 * 不能残留旧医疗语义或旧品牌定位。
 */
import { readFileSync } from 'node:fs'
import path from 'node:path'

import { describe, expect, it } from 'vitest'

const vuePath = path.resolve(process.cwd(), 'src/views/LoginView.vue')
const source = readFileSync(vuePath, 'utf8')

describe('登录页产品术语', () => {
  it('主文案与功能示例使用统一术语', () => {
    expect(source).toContain('云原生 AI 助手与智能运维平台')
    expect(source).toContain('创建应用与服务、分析日志、编写脚本、巡检集群')
  })

  it('不残留旧医疗语义与旧品牌定位', () => {
    for (const legacy of ['问诊', '体检', '云原生智能工作台']) {
      expect(source, `登录页不应包含 ${legacy}`).not.toContain(legacy)
    }
  })
})
