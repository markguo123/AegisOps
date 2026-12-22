package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func roleIDByName(t *testing.T, st store.Store, name string) string {
	t.Helper()
	roles, err := st.Roles().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range roles {
		if r.Name == name {
			return r.ID
		}
	}
	t.Fatalf("角色 %q 不存在", name)
	return ""
}

func userByUsername(t *testing.T, st store.Store, username string) *store.User {
	t.Helper()
	u, err := st.Users().GetByUsername(context.Background(), username)
	if err != nil {
		t.Fatalf("读取用户 %s: %v", username, err)
	}
	return u
}

func TestUsersRolesRequireAuth(t *testing.T) {
	p := newPlatformServer(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/users"},
		{http.MethodPost, "/api/v1/users"},
		{http.MethodPatch, "/api/v1/users/u-1"},
		{http.MethodDelete, "/api/v1/users/u-1"},
		{http.MethodGet, "/api/v1/roles"},
	} {
		body := ""
		if tc.method == http.MethodPost {
			body = `{"username":"x","password":"password123","roleId":"r"}`
		}
		resp, raw := p.do(t, tc.method, tc.path, "", body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s 未登录应 401, got %d: %s", tc.method, tc.path, resp.StatusCode, raw)
		}
	}
}

// TestUsersAdminCRUD 覆盖 admin 的创建/查重/列表/更新（改名+改密）/停用/删除主路径。
func TestUsersAdminCRUD(t *testing.T) {
	p := newPlatformServer(t)
	token := p.tokenAs(t, "admin", "admin-pw")
	userRole := roleIDByName(t, p.store, auth.RoleUser)

	createBody := fmt.Sprintf(`{"username":"alice","displayName":"Alice","password":"secret123","roleId":"%s"}`, userRole)
	resp, raw := p.do(t, http.MethodPost, "/api/v1/users", token, createBody)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建用户应 201, got %d: %s", resp.StatusCode, raw)
	}
	var created store.User
	decodeData(t, mustReplay(t, raw), &created)
	if created.ID == "" || created.Username != "alice" || created.RoleID != userRole || created.Status != "active" {
		t.Fatalf("创建结果不符: %+v", created)
	}

	// 重名 409。
	if resp, raw := p.do(t, http.MethodPost, "/api/v1/users", token, createBody); resp.StatusCode != http.StatusConflict {
		t.Fatalf("重名应 409, got %d: %s", resp.StatusCode, raw)
	}

	// 列表可读。
	resp, raw = p.do(t, http.MethodGet, "/api/v1/users", token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /users 应 200, got %d: %s", resp.StatusCode, raw)
	}
	if !strings.Contains(raw, "alice") {
		t.Fatal("用户列表未包含 alice")
	}

	// 角色列表含三角色。
	resp, raw = p.do(t, http.MethodGet, "/api/v1/roles", token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /roles 应 200, got %d: %s", resp.StatusCode, raw)
	}
	for _, want := range []string{auth.RoleAdmin, auth.RoleUser} {
		if !strings.Contains(raw, `"name":"`+want+`"`) {
			t.Fatalf("角色列表缺少 %q", want)
		}
	}

	// 改名 + 改密。
	patchBody := `{"displayName":"Alice Renamed","password":"newpass456"}`
	resp, raw = p.do(t, http.MethodPatch, "/api/v1/users/"+created.ID, token, patchBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("更新用户应 200, got %d: %s", resp.StatusCode, raw)
	}
	var updated store.User
	decodeData(t, mustReplay(t, raw), &updated)
	if updated.DisplayName != "Alice Renamed" {
		t.Fatalf("displayName 未更新: %+v", updated)
	}
	// 新密码可登录。
	if resp, _, _ := login(t, p.ts, `{"username":"alice","password":"newpass456"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("改密后新密码应可登录, got %d", resp.StatusCode)
	}

	// 停用后登录被拒。
	if resp, raw := p.do(t, http.MethodPatch, "/api/v1/users/"+created.ID, token, `{"status":"disabled"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("停用应 200, got %d: %s", resp.StatusCode, raw)
	}
	if resp, _, _ := login(t, p.ts, `{"username":"alice","password":"newpass456"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("停用用户登录应 401, got %d", resp.StatusCode)
	}

	// 删除后不再出现。
	if resp, raw := p.do(t, http.MethodDelete, "/api/v1/users/"+created.ID, token, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("删除应 200, got %d: %s", resp.StatusCode, raw)
	}
	resp, raw = p.do(t, http.MethodGet, "/api/v1/users", token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /users 应 200, got %d", resp.StatusCode)
	}
	if strings.Contains(raw, "alice") {
		t.Fatal("删除后用户列表仍含 alice")
	}
}

// TestUsersPermissionDenied 验证权限判定落在 Permission 层：
// user / operator 不持 user.manage，全部返回 403 且不产生副作用。
func TestUsersPermissionDenied(t *testing.T) {
	p := newPlatformServer(t)
	tokens := map[string]string{}
	for _, role := range []string{auth.RoleUser} {
		tokens[role] = createUserWithRole(t, p, "denied-"+role, role)
	}
	// 基线 = bootstrap admin + 两个无权限测试账号；越权请求后数量不得变化。
	before, err := p.store.Users().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for role, token := range tokens {
		if resp, raw := p.do(t, http.MethodGet, "/api/v1/users", token, ""); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s 读取用户应 403, got %d: %s", role, resp.StatusCode, raw)
		}
		if resp, raw := p.do(t, http.MethodPost, "/api/v1/users", token, `{"username":"x","password":"password123","roleId":"r"}`); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s 创建用户应 403, got %d: %s", role, resp.StatusCode, raw)
		}
		if resp, raw := p.do(t, http.MethodGet, "/api/v1/roles", token, ""); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s 读取角色应 403, got %d: %s", role, resp.StatusCode, raw)
		}
	}
	// 越权尝试不得产生任何用户：数量与前置基线一致。
	after, err := p.store.Users().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("越权创建泄入 Store, users %d -> %d", len(before), len(after))
	}
}

// TestUsersProtectedAdmin 验证即使存在其他管理员，内置管理员仍受保护。
// 登录用户禁止停用或降级自己的账号。
func TestUsersProtectedAdmin(t *testing.T) {
	p := newPlatformServer(t)
	token := p.tokenAs(t, "admin", "admin-pw")
	admin := userByUsername(t, p.store, auth.DefaultAdminUsername)
	userRole := roleIDByName(t, p.store, auth.RoleUser)
	adminRole := roleIDByName(t, p.store, auth.RoleAdmin)

	// 内置 admin 自己不能停用/降级自己（先命中当前用户保护 400）。
	if resp, raw := p.do(t, http.MethodPatch, "/api/v1/users/"+admin.ID, token, `{"status":"disabled"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("停用自己的账号应 400, got %d: %s", resp.StatusCode, raw)
	}
	patchSelf := fmt.Sprintf(`{"roleId":"%s"}`, userRole)
	if resp, raw := p.do(t, http.MethodPatch, "/api/v1/users/"+admin.ID, token, patchSelf); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("降级自己的账号应 400, got %d: %s", resp.StatusCode, raw)
	}

	admin2Body := fmt.Sprintf(`{"username":"admin2","displayName":"Admin 2","password":"admin2-pw-123","roleId":"%s"}`, adminRole)
	if resp, raw := p.do(t, http.MethodPost, "/api/v1/users", token, admin2Body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create second administrator: %d %s", resp.StatusCode, raw)
	}
	token2 := p.tokenAs(t, "admin2", "admin2-pw-123")
	for _, req := range []struct{ method, body string }{
		{http.MethodPatch, `{"status":"disabled"}`},
		{http.MethodPatch, patchSelf},
		{http.MethodPatch, `{"password":"another-password"}`},
		{http.MethodDelete, ""},
	} {
		if resp, raw := p.do(t, req.method, "/api/v1/users/"+admin.ID, token2, req.body); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("builtin administrator must be protected: %d %s", resp.StatusCode, raw)
		}
	}
	if resp, raw := p.do(t, http.MethodGet, "/api/v1/auth/me", token, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("rejected changes must preserve the session: %d %s", resp.StatusCode, raw)
	}

}

// TestMeReportsAccountSource 锁 /auth/me 的来源字段：未绑定外部身份的账号一律报 local，
// 前端据此决定右上角显示登录名（本地账号）还是 IdP 回传的登录名（企业 SSO 账号）。
func TestMeReportsAccountSource(t *testing.T) {
	p := newPlatformServer(t)
	token := p.tokenAs(t, "admin", "admin-pw")
	resp, raw := p.do(t, http.MethodGet, "/api/v1/auth/me", token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("读取自身信息应 200, got %d: %s", resp.StatusCode, raw)
	}
	var me struct {
		User store.User `json:"user"`
	}
	decodeData(t, mustReplay(t, raw), &me)
	if me.User.Username != auth.DefaultAdminUsername || me.User.Source != store.UserSourceLocal {
		t.Fatalf("/auth/me 应回填 source=%s, got %+v", store.UserSourceLocal, me.User)
	}
}

// TestUsersNeverEchoPassword 是红线用例：创建/列表响应不得出现明文口令，
// 且解码出的 PasswordHash 字段必须为空（json:"-" 已遮挡）。
func TestUsersNeverEchoPassword(t *testing.T) {
	p := newPlatformServer(t)
	token := p.tokenAs(t, "admin", "admin-pw")
	userRole := roleIDByName(t, p.store, auth.RoleUser)
	const plain = "s3cret-pass-987"

	body := fmt.Sprintf(`{"username":"bob","displayName":"Bob","password":"%s","roleId":"%s"}`, plain, userRole)
	resp, raw := p.do(t, http.MethodPost, "/api/v1/users", token, body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建用户应 201, got %d: %s", resp.StatusCode, raw)
	}
	if strings.Contains(raw, plain) {
		t.Fatal("创建响应泄漏口令明文")
	}
	var u store.User
	decodeData(t, mustReplay(t, raw), &u)
	if u.PasswordHash != "" {
		t.Fatal("响应回显了 PasswordHash")
	}

	resp, raw = p.do(t, http.MethodGet, "/api/v1/users", token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /users 应 200, got %d", resp.StatusCode)
	}
	if strings.Contains(raw, plain) {
		t.Fatal("用户列表泄漏口令明文")
	}
}

// TestUsersListMarksSource 锁企业登录账号在用户列表里的可见性：账号本身、
// 身份资料（displayName/email）与来源标识 source 都要能拿到，
// 否则管理员只能看到一串 oidc-随机串，分不清账号从哪来。
func TestUsersListMarksSource(t *testing.T) {
	p := newPlatformServer(t)
	token := p.tokenAs(t, "admin", "admin-pw")
	userRole := roleIDByName(t, p.store, auth.RoleUser)

	candidate := &store.User{
		ID:          "u-src-ext",
		Username:    "oidc-SRCOIDC",
		DisplayName: "外部用户",
		Email:       "ext@example.com",
		RoleID:      userRole,
	}
	if _, err := p.store.Users().ResolveIdentity(context.Background(), "https://idp.example.com/oidc", "subject-ext", candidate); err != nil {
		t.Fatalf("resolve identity: %v", err)
	}

	resp, raw := p.do(t, http.MethodGet, "/api/v1/users", token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /users 应 200, got %d: %s", resp.StatusCode, raw)
	}
	for _, want := range []string{`"username":"oidc-SRCOIDC"`, `"displayName":"外部用户"`, `"email":"ext@example.com"`, `"source":"oidc"`, `"source":"local"`} {
		if !strings.Contains(raw, want) {
			t.Fatalf("用户列表应包含 %s, got %s", want, raw)
		}
	}
}

func TestUserSearchMatchesRoleAndUsername(t *testing.T) {
	p := newPlatformServer(t)
	token := p.tokenAs(t, "admin", "admin-pw")
	if err := p.store.Users().Create(context.Background(), &store.User{ID: "external", Username: "oidc-random", DisplayName: "测试姓名", Email: "Example_123@example.org", RoleID: roleIDByName(t, p.store, "user"), Status: "active"}); err != nil {
		t.Fatal(err)
	}
	for _, example := range []struct {
		query string
		want  int
	}{
		{"q=ADMiN&page=1", 1},
		{"q=测试姓", 1}, {"q=example_12", 1}, {"q=EXAMPLE.ORG&roles=user", 1}, {"q=测试姓&roles=admin", 0},
		{"q=%E7%AE%A1%E7%90%86%E5%91%98", 1},
		{"q=%25", 0},
		{"roles=user&q=admin", 0},
		{"q=admin&page=2", 1},
	} {
		response, raw := p.do(t, http.MethodGet, "/api/v1/users?"+example.query, token, "")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("search %s: %d %s", example.query, response.StatusCode, raw)
		}
		var result struct {
			Data store.UserPage `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			t.Fatal(err)
		}
		if result.Data.Total != example.want || result.Data.Items == nil {
			t.Fatalf("search %s: %+v", example.query, result.Data)
		}
		if result.Data.Page == 2 && len(result.Data.Items) != 0 {
			t.Fatalf("page 2 should be empty: %+v", result.Data)
		}
	}
}

func TestClusterDelegationHTTPRequiresBinding(t *testing.T) {
	p := newPlatformServer(t)
	adminToken := p.tokenAs(t, "admin", "admin-pw")
	admin, err := p.store.Users().GetByUsername(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	var userRole string
	roles, err := p.store.Roles().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range roles {
		if role.Name == "user" {
			userRole = role.ID
		}
	}
	for _, name := range []string{"delegator", "recipient"} {
		_, err = p.authSvc.CreateUser(context.Background(), auth.CreateUserRequest{Username: name, Password: "delegation-password", RoleID: userRole})
		if err != nil {
			t.Fatal(err)
		}
	}
	issuer, err := p.store.Users().GetByUsername(context.Background(), "delegator")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.store.Clusters().Create(context.Background(), &store.Cluster{ID: "prod", Name: "prod"}); err != nil {
		t.Fatal(err)
	}
	token := p.tokenAs(t, "delegator", "delegation-password")
	path := "/api/v1/clusters/prod/delegations"
	if response, raw := p.do(t, http.MethodGet, path, token, ""); response.StatusCode != http.StatusForbidden {
		t.Fatalf("must deny without binding: %d %s", response.StatusCode, raw)
	}
	bindingPath := "/api/v1/users/" + issuer.ID + "/cluster-bindings"
	body := `{"expectedRevision":0,"reason":"test","upsert":[{"clusterId":"prod","delegationPolicy":{"namespaces":["orders"],"actions":["read"],"maxDays":7}}]}`
	if response, raw := p.do(t, http.MethodPut, bindingPath, adminToken, body); response.StatusCode != http.StatusOK {
		t.Fatalf("grant: %d %s (%s)", response.StatusCode, raw, admin.ID)
	}
	body = fmt.Sprintf(`{"username":"recipient","namespaces":["orders"],"actions":["read"],"expiresAt":%q,"reason":"test"}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
	response, raw := p.do(t, http.MethodPost, path, token, body)
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("delegate: %d %s", response.StatusCode, raw)
	}
	var result struct {
		Data store.ClusterDelegation `json:"data"`
	}
	if err = json.Unmarshal([]byte(raw), &result); err != nil || result.Data.ID == "" {
		t.Fatalf("grant response: %s %v", raw, err)
	}
	if response, raw = p.do(t, http.MethodGet, path, token, ""); response.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %s", response.StatusCode, raw)
	}
	if response, raw = p.do(t, http.MethodDelete, path+"/"+result.Data.ID, token, ""); response.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d %s", response.StatusCode, raw)
	}
}

func TestAccountBindingsAtomic(t *testing.T) {
	p := newPlatformServer(t)
	ctx := context.Background()
	token := p.tokenAs(t, "admin", "admin-pw")
	if err := p.store.Clusters().Create(ctx, &store.Cluster{ID: "prod", Name: "prod"}); err != nil {
		t.Fatal(err)
	}
	role := roleIDByName(t, p.store, "user")
	create := fmt.Sprintf(`{"username":"newmanager","password":"password-test","roleId":%q,"clusterBindings":{"expectedRevision":0,"reason":"test","upsert":[{"clusterId":"missing"}]}}`, role)
	res, _ := p.do(t, "POST", "/api/v1/accounts-with-bindings", token, `{"username":"incomplete","password":"password-test"}`)
	if res.StatusCode != 400 {
		t.Fatal(res.StatusCode)
	}
	res, _ = p.do(t, "POST", "/api/v1/accounts-with-bindings", token, create)
	if res.StatusCode != 404 {
		t.Fatal(res.StatusCode)
	}
	if u, _ := p.store.Users().GetByUsername(ctx, "newmanager"); u != nil {
		t.Fatal("partial creation")
	}
	res, raw := p.do(t, "POST", "/api/v1/accounts-with-bindings", token, strings.Replace(create, "missing", "prod", 1))
	if res.StatusCode != 201 {
		t.Fatal(raw)
	}
	u, err := p.store.Users().GetByUsername(ctx, "newmanager")
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/accounts-with-bindings/" + u.ID
	ordinary := p.tokenAs(t, "newmanager", "password-test")
	for _, endpoint := range []string{"/api/v1/clusters/prod/delegation-namespaces", "/api/v1/users"} {
		if response, _ := p.do(t, "GET", endpoint, ordinary, ""); response.StatusCode != 403 {
			t.Fatalf("cluster manager cannot access %s: %d", endpoint, response.StatusCode)
		}
	}
	if response, _ := p.do(t, "PATCH", path, ordinary, create); response.StatusCode != 403 {
		t.Fatal(response.StatusCode)
	}
	res, raw = p.do(t, "GET", "/api/v1/users?q=newmanager&roles=cluster_admin", token, "")
	if !strings.Contains(raw, `"managedClusters":["prod"]`) {
		t.Fatal(raw)
	}
	b, err := p.store.ClusterRoleBindings().List(ctx, u.ID)
	if err != nil || len(b) != 1 {
		t.Fatal(err)
	}
	patch := fmt.Sprintf(`{"displayName":"changed","clusterBindings":{"expectedRevision":1,"reason":"test","removeBindingIds":[%q],"upsert":[{"clusterId":"missing"}]}}`, b[0].ID)
	res, _ = p.do(t, "PATCH", path, token, patch)
	if res.StatusCode != 404 {
		t.Fatal(res.StatusCode)
	}
	after, _ := p.store.Users().Get(ctx, u.ID)
	b, _ = p.store.ClusterRoleBindings().List(ctx, u.ID)
	if after.DisplayName == "changed" || len(b) != 1 {
		t.Fatal("partial edit")
	}
	patch = strings.Replace(patch, `,"upsert":[{"clusterId":"missing"}]`, "", 1)
	res, raw = p.do(t, "PATCH", path, token, patch)
	if res.StatusCode != 200 {
		t.Fatal(raw)
	}
	res, _ = p.do(t, "PATCH", path, token, patch)
	if res.StatusCode != 409 {
		t.Fatal(res.StatusCode)
	}
}
