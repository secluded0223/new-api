import assert from 'node:assert/strict'
import { describe, test } from 'node:test'

import {
  DEFAULT_CREATIVE_WORKSPACE_URL,
  getCreativeWorkspaceURL,
  isCreativeWorkspaceURL,
} from '../creative-workspace.ts'

describe('创作工作台目标地址', () => {
  test('接受 HTTP 和 HTTPS 站点地址并保留路径与查询参数', () => {
    for (const value of [
      'http://127.0.0.1:5182',
      'https://example.com/studio?view=images',
    ]) {
      assert.equal(isCreativeWorkspaceURL(value), true)
      assert.equal(getCreativeWorkspaceURL(value), value)
    }
  })

  test('拒绝非网页协议、凭据、相对地址和浏览器可重解释的异常地址', () => {
    for (const value of [
      'javascript:alert(1)',
      'data:text/html,test',
      '/studio',
      'https://user:pass@example.com',
      'https://user@example.com',
      'http:example.com',
      'https://example.com\\@evil.test',
      'https://example.com\n',
    ]) {
      assert.equal(isCreativeWorkspaceURL(value), false, value)
    }
  })

  test('缺失或无效的状态地址回退至共享默认站点', () => {
    for (const value of [undefined, null, '', 'javascript:alert(1)']) {
      assert.equal(
        getCreativeWorkspaceURL(value),
        DEFAULT_CREATIVE_WORKSPACE_URL
      )
    }
  })
})
