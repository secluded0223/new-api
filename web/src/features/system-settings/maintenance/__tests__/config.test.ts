import { describe, expect, test } from 'vitest'

import {
  parseHeaderNavModules,
  parseSidebarModulesAdmin,
  serializeHeaderNavModules,
  serializeSidebarModulesAdmin,
} from '../config.ts'

describe('创作工作台显示配置', () => {
  test('旧配置缺少新模块时顶部和侧栏均默认显示', () => {
    expect(parseHeaderNavModules('{"home":false}').creativeWorkspace).toBe(true)
    expect(
      parseSidebarModulesAdmin('{"console":{"enabled":true,"detail":false}}')
        .console.creativeWorkspace
    ).toBe(true)
  })

  test('两个入口的显示开关独立保存且保持布尔类型', () => {
    const header = parseHeaderNavModules('{"creativeWorkspace":false}')
    const sidebar = parseSidebarModulesAdmin(
      '{"console":{"enabled":true,"creativeWorkspace":true}}'
    )
    expect(header.creativeWorkspace).toBe(false)
    expect(sidebar.console.creativeWorkspace).toBe(true)
    expect(
      JSON.parse(serializeHeaderNavModules(header)).creativeWorkspace
    ).toBe(false)
    expect(
      JSON.parse(serializeSidebarModulesAdmin(sidebar)).console.creativeWorkspace
    ).toBe(true)
  })
})
