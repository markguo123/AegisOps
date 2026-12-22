package store

import (
	"context"
	"strings"
)

type UserSearch struct {
	Terms                                 []string
	Username, RoleKeyword, Status, Source string
	Roles                                 []string
	Page, PageSize                        int
}

type UserPage struct {
	Items    []*User `json:"items"`
	Total    int     `json:"total"`
	Page     int     `json:"page"`
	PageSize int     `json:"pageSize"`
}

func (st *userStore) SearchUsers(ctx context.Context, filter UserSearch) (UserPage, error) {
	const role = `CASE WHEN EXISTS (SELECT 1 FROM roles r WHERE r.id=u.role_id AND r.name='admin') THEN 'admin'
 WHEN EXISTS (SELECT 1 FROM cluster_role_bindings b JOIN clusters c ON c.id=b.cluster_id
 WHERE b.user_id=u.id AND (b.expires_at IS NULL OR b.expires_at > CURRENT_TIMESTAMP)) THEN 'cluster_admin' ELSE 'user' END`
	const label = "CASE " + role + " WHEN 'admin' THEN '平台管理员' WHEN 'cluster_admin' THEN '集群管理员' ELSE '普通用户' END"
	conditions := []string{"u.status <> 'deleted'"}
	args := []any{}
	like := func(term string) string {
		return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(term)) + "%"
	}
	for _, term := range filter.Terms {
		conditions = append(conditions, "(LOWER(u.username) LIKE ? ESCAPE '!' OR LOWER(u.display_name) LIKE ? ESCAPE '!' OR LOWER(u.email) LIKE ? ESCAPE '!' OR LOWER("+role+") LIKE ? ESCAPE '!' OR ("+label+") LIKE ? ESCAPE '!')")
		value := like(term)
		args = append(args, value, value, value, value, value)
	}
	if filter.Username != "" {
		conditions = append(conditions, "LOWER(u.username) LIKE ? ESCAPE '!'")
		args = append(args, like(filter.Username))
	}
	if filter.RoleKeyword != "" {
		conditions = append(conditions, "(LOWER("+role+") LIKE ? ESCAPE '!' OR ("+label+") LIKE ? ESCAPE '!')")
		value := like(filter.RoleKeyword)
		args = append(args, value, value)
	}
	if len(filter.Roles) > 0 {
		placeholders := make([]string, len(filter.Roles))
		for i, r := range filter.Roles {
			placeholders[i] = "?"
			args = append(args, r)
		}
		conditions = append(conditions, role+" IN ("+strings.Join(placeholders, ",")+")")
	}
	if filter.Source != "" {
		conditions = append(conditions, `(CASE WHEN NOT EXISTS(SELECT 1 FROM user_identities i WHERE i.user_id=u.id) THEN 'local'
 WHEN (SELECT MIN(i.issuer) FROM user_identities i WHERE i.user_id=u.id) LIKE 'portal:%' THEN 'portal'
 WHEN u.password_hash='' THEN 'oidc' ELSE 'local+oidc' END)=?`)
		args = append(args, filter.Source)
	}
	if filter.Status != "" {
		conditions = append(conditions, "u.status=?")
		args = append(args, filter.Status)
	}
	where := "WHERE " + strings.Join(conditions, " AND ")
	page := UserPage{Page: filter.Page, PageSize: filter.PageSize}
	// Count and page use a shared snapshot so concurrent updates cannot skew totals.
	tx, err := st.s.db.BeginTx(ctx, nil)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM users u "+where, args...).Scan(&page.Total); err != nil {
		return page, err
	}
	page.Items, err = queryUsersWithRole(ctx, tx, role, where+" ORDER BY LOWER(u.username), u.id LIMIT ? OFFSET ?", append(args, filter.PageSize, (filter.Page-1)*filter.PageSize))
	if err != nil {
		return page, err
	}
	if page.Items == nil {
		page.Items = []*User{}
	}
	var ids []any
	byID := map[string]*User{}
	for _, u := range page.Items {
		u.LegacyProtected = u.ID == st.s.legacyGuard
		if u.DisplayRole == "cluster_admin" {
			ids = append(ids, u.ID)
			byID[u.ID] = u
		}
	}
	if len(ids) > 0 {
		rows, e := tx.QueryContext(ctx, `SELECT b.user_id,c.name FROM cluster_role_bindings b JOIN clusters c ON c.id=b.cluster_id
 WHERE (b.expires_at IS NULL OR b.expires_at>CURRENT_TIMESTAMP) AND b.user_id IN (`+strings.Repeat("?,", len(ids)-1)+`?) ORDER BY c.name`, ids...)
		if e != nil {
			return page, e
		}
		defer rows.Close()
		for rows.Next() {
			var id, name string
			if e = rows.Scan(&id, &name); e != nil {
				return page, e
			}
			if u := byID[id]; u != nil {
				u.ManagedClusters = append(u.ManagedClusters, name)
			}
		}
		if e = rows.Err(); e != nil {
			return page, e
		}
	}
	return page, tx.Commit()
}
