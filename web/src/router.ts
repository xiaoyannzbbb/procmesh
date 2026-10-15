import { createRouter, createWebHistory, type RouteRecordRaw } from "vue-router";
import { loadSession } from "./lib/session";
import { i18n } from "./lib/i18n";
import { loadRouteTranslations } from "./lib/language";

const AppShell = () => import("./components/AppShell.vue");
const AuditPage = () => import("./pages/AuditPage.vue");
const LoginPage = () => import("./pages/LoginPage.vue");
const NodeDetailPage = () => import("./pages/NodeDetailPage.vue");
const NodesPage = () => import("./pages/NodesPage.vue");
const OverviewPage = () => import("./pages/OverviewPage.vue");
const ProcessCreatePage = () => import("./pages/ProcessCreatePage.vue");
const ProcessDetailPage = () => import("./pages/ProcessDetailPage.vue");
const ProcessesPage = () => import("./pages/ProcessesPage.vue");
const AlertsPage = () => import("./pages/AlertsPage.vue");
const BackupPage = () => import("./pages/BackupPage.vue");
const DisasterReplicaPage = () => import("./pages/DisasterReplicaPage.vue");
const BatchesPage = () => import("./pages/BatchesPage.vue");
const GroupsPage = () => import("./pages/GroupsPage.vue");
const RolesPage = () => import("./pages/RolesPage.vue");
const UsersPage = () => import("./pages/UsersPage.vue");
const ProfilePage = () => import("./pages/ProfilePage.vue");
const UpdatesPage = () => import("./pages/UpdatesPage.vue");

const routes: RouteRecordRaw[] = [
  { path: "/login", component: LoginPage, meta: { public: true } },
  {
    path: "/",
    component: AppShell,
    children: [
      { path: "", component: OverviewPage },
      { path: "nodes", component: NodesPage, meta: { i18nNamespaces: ["nodes"] } },
      { path: "nodes/:id", component: NodeDetailPage, meta: { i18nNamespaces: ["nodes", "processes", "process", "metrics"] } },
      { path: "processes", component: ProcessesPage, meta: { i18nNamespaces: ["processes", "process"] } },
      { path: "processes/new", component: ProcessCreatePage, meta: { i18nNamespaces: ["processes", "processConfig", "nodes", "process"] } },
      { path: "processes/:idOrName", component: ProcessDetailPage, meta: { i18nNamespaces: ["processes", "processDetail", "processConfig", "processLogs", "nodes", "metrics", "process"] } },
      { path: "groups", component: GroupsPage, meta: { i18nNamespaces: ["groups", "nodes"] } },
      { path: "batches", component: BatchesPage, meta: { i18nNamespaces: ["groups", "nodes"] } },
      { path: "batches/:id", component: BatchesPage, meta: { i18nNamespaces: ["groups", "nodes"] } },
      { path: "alerts", component: AlertsPage, meta: { i18nNamespaces: [] } },
      { path: "backup", component: BackupPage, meta: { i18nNamespaces: ["backup"] } },
      { path: "disaster-replica", component: DisasterReplicaPage, meta: { i18nNamespaces: ["replica"] } },
      { path: "updates", component: UpdatesPage, meta: { i18nNamespaces: ["updates"] } },
      { path: "users", component: UsersPage, meta: { i18nNamespaces: ["users", "roles"] } },
      { path: "roles", component: RolesPage, meta: { i18nNamespaces: ["roles", "users"] } },
      { path: "audit", component: AuditPage, meta: { i18nNamespaces: ["auditPage", "audit"] } },
      { path: "profile", component: ProfilePage, meta: { i18nNamespaces: ["profile"] } },
    ],
  },
];

export const router = createRouter({
  history: createWebHistory(),
  routes,
});

router.beforeEach(async (to) => {
  const me = await loadSession();
  if (!me && to.path !== "/login") {
    return { path: "/login", query: { next: to.fullPath } };
  }
  if (me && to.path === "/login") {
    return { path: "/" };
  }

  const namespaces = to.meta.i18nNamespaces as string[] | undefined;
  await loadRouteTranslations(i18n, namespaces);
  return true;
});
