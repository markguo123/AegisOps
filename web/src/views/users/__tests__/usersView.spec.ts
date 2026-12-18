import { createPinia, setActivePinia } from 'pinia'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { TOKEN_KEY, USER_KEY } from '@/api/request'
import UsersView from '@/views/users/UsersView.vue'

/**
 * P3.12 用户与权限页面回归：左 rail 四分区 + 全宽内容。
 *
 * 有 user.manage 的管理员进入完整管理视图（用户/角色/授权/Token）；
 * 无权限角色只看到 TechEmptyState，且不渲染任何管理入口。
 */

function envelopeResponse<T>(status: number, data: T): Response {
  return new Response(
    JSON.stringify({
      request_id: 'req-test',
      timestamp: new Date().toISOString(),
      data,
    }),
    { status, headers: { 'Content-Type': 'application/json' } },
  )
}

function makeUser(id: string, username: string, roleId: string): Record<string, unknown> {
  return {
    id,
    username,
    displayName: `显示名 ${username}`,
    roleId,
    status: 'active',
    createdAt: '2026-10-20T00:00:00Z',
    updatedAt: '2026-10-20T00:00:00Z',
  }
}

function makeRole(id: string, name: string, permissions: string[]): Record<string, unknown> {
  return {
    id,
    name,
    description: `${name} 角色`,
    permissions,
    createdAt: '2026-10-01T00:00:00Z',
    updatedAt: '2026-10-01T00:00:00Z',
  }
}

function makeGrant(id: string, principalId: string): Record<string, unknown> {
  return {
    id,
    principalType: 'user',
    principalId,
    clusterId: 'cluster-demo',
    namespaces: ['ns-a', 'ns-b'],
    permissions: ['*'],
    expiresAt: '2030-01-01T00:00:00Z',
    createdBy: 'admin',
    createdAt: '2026-10-20T00:00:00Z',
    updatedAt: '2026-10-20T00:00:00Z',
  }
}

function makeToken(id: string, name: string): Record<string, unknown> {
  return {
    id,
    userId: 'u-admin',
    name,
    expiresAt: '2030-01-01T00:00:00Z',
    status: 'active',
    createdAt: '2026-10-20T00:00:00Z',
    updatedAt: '2026-10-20T00:00:00Z',
  }
}

function installFetch(): void {
  const tokens = [makeToken('t-1', 'cli')]
  // ssoUser 模拟企业 OIDC 首次登录自动建档的账号：无本地口令，来源由后端回填。
  const ssoUser = {
    ...makeUser('u-sso', 'oidc-SRCOIDC', 'user'),
    displayName: '外部用户',
    email: 'ext@example.com',
    source: 'oidc',
  }
  const users = [
    makeUser('u-admin', 'admin', 'admin'),
    makeUser('u-alice', 'alice', 'user'),
    ssoUser,
    { ...makeUser('u-portal','portal-EXTERNAL','user'), source: 'portal', displayName: '', email: 'portal@example.org' },
  ]
  const operatorRole = makeRole('operator', 'operator', [])
  operatorRole.permissions = null
  const roles = [
    makeRole('admin', 'admin', ['*']),
    operatorRole,
    makeRole('user', 'user', []),
  ]
  const grants = [makeGrant('g-1', 'u-alice')]
  vi.stubGlobal(
    'fetch',
    vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.endsWith('/accounts-with-bindings')) return envelopeResponse(201, users[1])
      if (url.endsWith('/roles')) {
        return envelopeResponse(200, roles)
      }
      if (url.endsWith('/grants')) {
        return envelopeResponse(200, grants)
      }
      if (url.includes('/users/') && url.endsWith('/tokens')) {
        return envelopeResponse(200, tokens)
      }
      if (url.includes('/users?')) {
        return envelopeResponse(200, { items: users, total: users.length, page: 1, pageSize: 20 })
      }
      if (url.endsWith('/delegation-namespaces')) return envelopeResponse(200, ['orders','payments'])
      if (url.endsWith('/clusters')) return envelopeResponse(200, [{ id: 'prod-a', name: '生产 A' }])
      if (url.endsWith('/users/u-alice/cluster-bindings')) return envelopeResponse(200, { items: [], revision: 0 })
      if (url.endsWith('/users')) {
        return envelopeResponse(200, users)
      }
      throw new Error(`unexpected fetch url: ${url}`)
    }),
  )
}

enableAutoUnmount(afterEach)

describe('UsersView 用户与权限（P3.12）', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
    localStorage.clear()
  })

  describe('管理员视图', () => {
    beforeEach(() => {
      localStorage.setItem(TOKEN_KEY, 'tok-test')
      localStorage.setItem(
        USER_KEY,
        JSON.stringify({ userId: 'u-admin', username: 'admin', displayName: '管理员', role: 'admin' }),
      )
      setActivePinia(createPinia())
      installFetch()
    })

    it('渲染左 rail 四分区、统计卡与账号列表', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()
      await vi.waitFor(() => expect(wrapper.findAll('.rail-item')).toHaveLength(4))

      expect(wrapper.find('.users-rail').exists()).toBe(true)
      expect(wrapper.find('.users-content').exists()).toBe(true)
      expect(wrapper.findAll('.rail-item').map((item) => item.text())).toEqual([
        expect.stringContaining('用户管理'),
        expect.stringContaining('角色与权限'),
        expect.stringContaining('授权委派'),
        expect.stringContaining('企业登录'),
      ])
      expect(wrapper.findAll('.stat')).toHaveLength(3)
      expect(wrapper.text()).toContain('创建用户')
      expect(wrapper.text()).toContain('alice')
      expect(wrapper.text()).not.toContain('password')
    })

    it('账号列表标记来源并展示企业身份回传的邮箱', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()
      await vi.waitFor(() => expect(wrapper.findAll('.rail-item')).toHaveLength(4))

      // OIDC 和 Portal 建档的账号带 sso 标记，本地口令账号一律回落为「本地」。
      expect(wrapper.findAll('.pill.sso')).toHaveLength(2)
      expect(wrapper.text()).toContain('效能平台')
      expect(wrapper.text()).not.toContain('portal-EXTERNAL')
      expect(wrapper.text()).toContain('企业SSO')
      expect(wrapper.text()).toContain('ext@example.com')
      expect(wrapper.text()).not.toContain('oidc-SRCOIDC')
      expect(wrapper.findAll('.account-title').map(item => item.text())).toEqual(['admin','alice','外部用户','portal@example.org'])
      await wrapper.findAll('.account-title')[2]!.trigger('click')
      await flushPromises()
      expect(wrapper.text()).toContain('oidc-SRCOIDC')
      expect(wrapper.text()).toContain('本地')
    })

    it('切换到角色分区展示权限矩阵', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()
      await vi.waitFor(() => expect(wrapper.findAll('.rail-item')).toHaveLength(4))

      const roleButton = wrapper.findAll('.rail-item')[1]!
      await roleButton.trigger('click')
      await vi.waitFor(() => expect(wrapper.findAll('.role-card')).toHaveLength(3))

      expect(wrapper.text()).toContain('角色与权限矩阵')
      expect(wrapper.text()).toContain('平台功能全量权限 *')
      const clusterRole = wrapper.findAll('.role-card')[1]!
      expect(clusterRole.text()).toContain('集群管理员')
      expect(clusterRole.text()).toContain('cluster_admin')
      await clusterRole.find('button').trigger('click')
      const user = wrapper.findAll('.list-item').find((item) => item.text().includes('alice'))!
      await user.findAll('button').find((button) => button.text() === '编辑')!.trigger('click')
      await flushPromises()
      expect(wrapper.findAllComponents({ name: 'ElDialog' }).some(
        (dialog) => dialog.props('title') === '编辑用户' && dialog.props('modelValue') === true,
      )).toBe(true)
    })

    it('创建用户统一提供三种角色，默认普通用户', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()
      await vi.waitFor(() => expect(wrapper.findAll('.rail-item')).toHaveLength(4))

      const createButton = wrapper.findAll('button').find((button) => button.text().includes('创建用户'))
      expect(createButton).toBeDefined()
      await createButton!.trigger('click')
      await flushPromises()

      const roleSelect = wrapper
        .findAllComponents({ name: 'ElSelect' })
        .find((select) => select.props('placeholder') === '选择角色')
      expect(roleSelect).toBeDefined()
      expect(roleSelect!.props('modelValue')).toBe('user')

      await roleSelect!.find('.el-select__wrapper').trigger('click')
      await flushPromises()
      const labels = Array.from(document.querySelectorAll('.el-select-dropdown__item'))
        .map((item) => item.textContent?.trim() ?? '')
        .filter(Boolean)
      expect(labels).toEqual(expect.arrayContaining(['普通用户', '平台管理员', '集群管理员']))
    })

    it('集群管理员必须选集群，单次提交账号和绑定，默认不委派', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()
      await wrapper.findAll('button').find(b => b.text().includes('创建用户'))!.trigger('click')
      await flushPromises()
      const select = (placeholder: string) => wrapper.findAllComponents({ name: 'ElSelect' })
        .find(c => c.props('placeholder') === placeholder)!
      select('选择角色').vm.$emit('update:modelValue', 'cluster_admin')
      await flushPromises()
      await wrapper.get('input[placeholder="登录账号"]').setValue('test-manager')
      await wrapper.get('input[placeholder="至少 8 位"]').setValue('test-password')
      const save = wrapper.findAll('button').find(b => b.text() === '保存')!
      const writes = () => vi.mocked(fetch).mock.calls.filter(([url]) => String(url).endsWith('/accounts-with-bindings'))
      await save.trigger('click')
      expect(writes()).toHaveLength(0)
      select('选择一个或多个集群').vm.$emit('update:modelValue', ['prod-a'])
      await flushPromises()
      expect(wrapper.text()).toContain('仅本人管理')
      await wrapper.get('input[placeholder="填写授权变更原因"]').setValue('运维交接')
      await save.trigger('click')
      await flushPromises()
      expect(writes()).toHaveLength(1)
      expect(JSON.parse(String(writes()[0]![1]?.body))).toMatchObject({
        roleId: 'user', clusterBindings: { expectedRevision: 0, reason: '运维交接',
          upsert: [{clusterId: 'prod-a', delegationPolicy: null}], removeBindingIds: [] },
      })
    })

    it('编辑已绑定用户时还原集群与委派范围，不再展示独立管理按钮', async () => {
      const original = fetch
      vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input).endsWith('/users/u-alice/cluster-bindings')) return envelopeResponse(200, {
          revision: 4, items: [{id: 'binding-4', clusterId: 'prod-a', expiresAt: null,
            delegationPolicy: { namespaces: ['orders'], actions: ['read'], maxDays: 7 } }],
        })
        return original(input, init)
      }))
      const wrapper = mount(UsersView)
      await flushPromises()
      const row = wrapper.findAll('.list-item').find(item => item.text().includes('alice'))!
      expect(row.text()).not.toContain('管理集群')
      await row.findAll('button').find(b => b.text() === '编辑')!.trigger('click')
      await flushPromises()
      const role = wrapper.findAllComponents({ name: 'ElSelect' }).find(c => c.props('placeholder') === '选择角色')!
      expect(role.props('modelValue')).toBe('cluster_admin')
      expect(wrapper.text()).toContain('不影响本人管理范围')
      expect(wrapper.text()).toContain('orders')
      expect(wrapper.find('input[placeholder="填写授权变更原因"]').exists()).toBe(false)
      role.vm.$emit('update:modelValue', 'user')
      await flushPromises()
      expect(wrapper.find('input[placeholder="填写授权变更原因"]').exists()).toBe(true)
    })

    it('切换到授权委派分区展示委派列表与有效期', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()
      await vi.waitFor(() => expect(wrapper.findAll('.rail-item')).toHaveLength(4))

      await wrapper.findAll('.rail-item')[2]!.trigger('click')
      await flushPromises()

      expect(wrapper.text()).toContain('授权委派')
      expect(wrapper.text()).toContain('alice')
      expect(wrapper.text()).toContain('ns-a / ns-b')
      expect(wrapper.text()).toContain('撤销')
    })

    it('委派命名空间按集群加载，多选且切换集群清空选择', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()
      await wrapper.findAll('.rail-item')[2]!.trigger('click')
      await flushPromises()
      await wrapper.findAll('button').find(b => b.text() === '新建委派')!.trigger('click')
      await flushPromises()
      const find = (placeholder: string) => wrapper.findAllComponents({ name: 'ElSelect' }).find(c => c.props('placeholder') === placeholder)!
      const ns = find('选择或输入命名空间')
      expect(ns.props('disabled')).toBe(true)
      const cluster = wrapper.findAllComponents({ name: 'ElSelect' }).find(c => c.findAllComponents({name:'ElOption'}).some(o => o.props('value') === 'prod-a'))!
      cluster.vm.$emit('update:modelValue', 'prod-a')
      cluster.vm.$emit('change', 'prod-a')
      await flushPromises()
      expect(ns.props('disabled')).toBe(false)
      ns.vm.$emit('visible-change', true)
      await flushPromises()
      expect(ns.findAllComponents({name:'ElOption'}).map(o => o.props('value'))).toEqual(['*','orders','payments'])
      ns.vm.$emit('update:modelValue', ['orders','payments'])
      await flushPromises()
      expect(ns.props('modelValue')).toEqual(['orders','payments'])
      cluster.vm.$emit('change', 'other')
      await flushPromises()
      expect(ns.props('modelValue')).toEqual([])
    })

    it('企业登录页面提供 OIDC 配置',async()=>{
 const wrapper=mount(UsersView);await flushPromises();await wrapper.findAll('.rail-item')[3]!.trigger('click');await flushPromises();expect(wrapper.text()).toContain('Issuer URL');expect(wrapper.text()).not.toContain('签发 Token')

    })
  })

  describe('无权限角色视图', () => {
    beforeEach(() => {
      localStorage.setItem(TOKEN_KEY, 'tok-test')
      localStorage.setItem(
        USER_KEY,
        JSON.stringify({ userId: 'u-user', username: 'user', displayName: '普通用户', role: 'user' }),
      )
      setActivePinia(createPinia())
      vi.stubGlobal(
        'fetch',
        vi.fn(async () => {
          throw new Error('no managed endpoint should be called')
        }),
      )
    })

    it('只展示空态，不渲染任何管理入口', async () => {
      const wrapper = mount(UsersView)
      await flushPromises()

      expect(wrapper.find('.users-rail').exists()).toBe(false)
      expect(wrapper.find('.stat-grid').exists()).toBe(false)
      expect(wrapper.text()).toContain('无平台管理权限')
      expect(wrapper.text()).toContain('user.manage')
      expect(wrapper.text()).not.toContain('创建用户')
    })
  })
})
