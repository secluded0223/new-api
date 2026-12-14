import assert from 'node:assert/strict'
import { describe, test } from 'node:test'

import {
  parseHeaderNavModules,
  parseSidebarModulesAdmin,
  serializeHeaderNavModules,
  serializeSidebarModulesAdmin,
} from '../config.ts'

describe('创作工作台显示配置', () => {
  test('旧配置缺少新模块时顶部和侧栏均默认显示', () => {
    assert.equal(
      parseHeaderNavModules('{"home":false}').creativeWorkspace,
      true
    )
    assert.equal(
      parseSidebarModulesAdmin('{"console":{"enabled":true,"detail":false}}')
        .console.creativeWorkspace,
      true
    )
  })

  test('两个入口的显示开关独立保存且保持布尔类型', () => {
    const header = parseHeaderNavModules('{"creativeWorkspace":false}')
    const sidebar = parseSidebarModulesAdmin(
      '{"console":{"enabled":true,"creativeWorkspace":true}}'
    )
    assert.equal(header.creativeWorkspace, false)
    assert.equal(sidebar.console.creativeWorkspace, true)
    assert.equal(
      JSON.parse(serializeHeaderNavModules(header)).creativeWorkspace,
      false
    )
    assert.equal(
      JSON.parse(serializeSidebarModulesAdmin(sidebar)).console
        .creativeWorkspace,
      true
    )
  })
})
