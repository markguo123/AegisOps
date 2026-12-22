import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'

import AppLayout from '@/layouts/AppLayout.vue'
import { useAuthStore } from '@/stores/auth'
import { hasPermission, PERM, permissionsOf } from '@/utils/permission'

const routes: RouteRecordRaw[] = [
  {
    path: '/login',
    name: 'login',
    component: () => import('@/views/LoginView.vue'),
    meta: { title: '登录', public: true },
  },
  {
    path: '/app',
    component: AppLayout,
    meta: { requiresAuth: true },
    children: [
      { path: '', redirect: '/app/chat' },
      { path: 'permissions', name: 'permissions', component: () => import('@/views/permissions/PermissionsView.vue'), meta: { title: '我的权限' } },
      { path: 'access-requests', name: 'access-requests', component: () => import('@/views/permissions/AccessReviewView.vue'), meta: { title: '权限申请处理' } },
      {
        path: 'chat',
        name: 'chat',
        component: () => import('@/views/chat/ChatView.vue'),
        meta: { title: 'AI 助手' },
      },
      {
        path: 'cluster',
        name: 'cluster',
        component: () => import('@/views/cluster/ClusterView.vue'),
        meta: { title: '集群' },
      },
      {
        // 报告路由不带 permission：后端只要求已认证，具体能看见哪几条由 owner/集群授权决定
        // （P8.5/P8.11）。在这里挂一个权限位反而会让人误以为存在"读所有报告"的开关。
        path: 'report',
        name: 'report',
        component: () => import('@/views/report/ReportsView.vue'),
        meta: { title: '智能巡检' },
      },
      {
        // 报告详情（P9）：同样不带 permission。可见性由后端按 owner/集群授权判定，
        // 越权与不存在同形 404，详情页拿不到内容时就诚实显示拿不到。
        path: 'report/:id',
        name: 'report-detail',
        component: () => import('@/views/report/ReportDetailView.vue'),
        meta: { title: '巡检报告' },
      },
      {
        path: 'skill',
        name: 'skill',
        component: () => import('@/views/skill/SkillView.vue'),
        meta: { title: 'Skill', permission: PERM.skillRead },
      },
      {
        // 治理菜单收敛为审计中心（P4.7 / 方案 28）：审批决定作为审计事件查询，
        // 确认动作仍在 Chat 内完成，不再有独立的审批中心页面。
        path: 'audit',
        name: 'audit',
        component: () => import('@/views/audit/AuditView.vue'),
        meta: { title: '审计中心', permission: PERM.auditRead },
      },
      {
        path: 'settings',
        name: 'settings',
        component: () => import('@/views/settings/SettingsView.vue'),
        meta: { title: '配置中心', permission: PERM.settingsRead },
      },
      {
        path: 'users',
        name: 'users',
        component: () => import('@/views/users/UsersView.vue'),
        meta: { title: '用户与权限', permission: PERM.userManage },
      },
    ],
  },
  { path: '/:pathMatch(.*)*', redirect: '/app/chat' },
]

const router = createRouter({
  history: createWebHistory(),
  routes,
})

router.beforeEach((to) => {
  const auth = useAuthStore()
  if (to.meta.requiresAuth && !auth.isAuthenticated) {
    return { name: 'login', query: to.fullPath === '/app/chat' ? {} : { redirect: to.fullPath } }
  }
  if (to.name === 'login' && auth.isAuthenticated) {
    return { path: '/app/chat' }
  }
  const required = to.meta.permission as string | undefined
  if (required && !hasPermission(permissionsOf(auth.role), required)) {
    return { name: 'chat' }
  }
  return true
})

export default router
