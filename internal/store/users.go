package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/genguzzz/restockd/internal/domain"
)

// ErrSubLimit 用户关注数已达上限。
var ErrSubLimit = errors.New("subscription limit reached")

// migrateUsers 普通用户与其商品关注。user_subs 按 (site_id, product_id) 建索引：补货时一次查出全部收件人。
func migrateUsers(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	tg_id INTEGER NOT NULL UNIQUE,
	tg_username TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	notify INTEGER NOT NULL DEFAULT 1,
	disabled INTEGER NOT NULL DEFAULT 0,
	tg_blocked INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	last_login_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS user_subs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	site_id TEXT NOT NULL,
	product_id TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE(user_id, site_id, product_id)
);
CREATE INDEX IF NOT EXISTS idx_user_subs_product ON user_subs(site_id, product_id)`)
	return err
}

// migrateUserStats 使用统计：用户最近活跃、累计推送数、最近推送时间；按天的推送总数。
func migrateUserStats(tx *sql.Tx) error {
	for _, column := range []string{"last_seen_at", "push_count", "last_push_at"} {
		if err := addColumn(tx, "users", column, `INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS push_daily (day TEXT PRIMARY KEY, pushes INTEGER NOT NULL DEFAULT 0)`)
	return err
}

const userColumns = `id, tg_id, tg_username, name, notify, disabled, tg_blocked, created_at, last_login_at, last_seen_at, push_count, last_push_at`

func scanUser(row interface{ Scan(...any) error }, extra ...any) (domain.User, error) {
	var user domain.User
	var created, login, seen, lastPush int64
	err := row.Scan(append([]any{&user.ID, &user.TelegramID, &user.TelegramUsername, &user.Name, &user.Notify, &user.Disabled, &user.TelegramBlocked, &created, &login, &seen, &user.PushCount, &lastPush}, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return user, ErrNotFound
	}
	user.CreatedAt = time.UnixMilli(created).UTC()
	user.LastLoginAt = millisOrZero(login)
	user.LastSeenAt = millisOrZero(seen)
	user.LastPushAt = millisOrZero(lastPush)
	return user, err
}

func millisOrZero(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// TouchUser 记最近活跃（距上次超过 5 分钟才写库，避免每个请求一次写）。
func (s *Store) TouchUser(ctx context.Context, id string) error {
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx, `UPDATE users SET last_seen_at=? WHERE id=? AND last_seen_at < ?`, now, id, now-int64(5*time.Minute/time.Millisecond))
	return err
}

// RecordPushes 记一批已发出的推送：各用户累计数与最近推送时间，以及当天总数。
func (s *Store) RecordPushes(ctx context.Context, userIDs []string, at time.Time) error {
	if len(userIDs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `UPDATE users SET push_count=push_count+1, last_push_at=? WHERE id=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, id := range userIDs {
		if _, err := stmt.ExecContext(ctx, at.UnixMilli(), id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO push_daily(day, pushes) VALUES(?, ?) ON CONFLICT(day) DO UPDATE SET pushes=pushes+excluded.pushes`, at.In(domain.DisplayZone).Format("2006-01-02"), len(userIDs)); err != nil {
		return err
	}
	return tx.Commit()
}

// UserStats 管理员看的使用统计。
type UserStats struct {
	Total     int `json:"total"`
	New7d     int `json:"new_7d"`
	Active7d  int `json:"active_7d"`
	Pushable  int `json:"pushable"`
	Blocked   int `json:"blocked"`
	Disabled  int `json:"disabled"`
	Subs      int `json:"subs"`
	Pushes24h int `json:"pushes_24h"`
	Pushes7d  int `json:"pushes_7d"`
	// Daily 最近 14 天每天推送数（北京时间日期，旧的在前，没有推送的日子为 0）。
	Daily []DayCount `json:"daily"`
	// TopProducts 关注人数最多的商品。
	TopProducts []ProductFollowers `json:"top_products"`
}

// DayCount 一天的数量。
type DayCount struct {
	Day   string `json:"day"`
	Count int    `json:"count"`
}

// ProductFollowers 商品与关注人数。
type ProductFollowers struct {
	SiteID    string `json:"site_id"`
	ProductID string `json:"product_id"`
	Followers int    `json:"followers"`
}

// UserStats 汇总统计。
func (s *Store) UserStats(ctx context.Context, now time.Time) (UserStats, error) {
	var st UserStats
	week := now.Add(-7 * 24 * time.Hour).UnixMilli()
	day := now.Add(-24 * time.Hour).UnixMilli()
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),
	COALESCE(SUM(created_at >= ?), 0),
	COALESCE(SUM(MAX(last_seen_at, last_login_at) >= ?), 0),
	COALESCE(SUM(disabled=0 AND tg_blocked=0 AND notify=1), 0),
	COALESCE(SUM(tg_blocked=1), 0),
	COALESCE(SUM(disabled=1), 0),
	COALESCE(SUM(last_push_at >= ?), 0)
FROM users`, week, week, day).Scan(&st.Total, &st.New7d, &st.Active7d, &st.Pushable, &st.Blocked, &st.Disabled, new(int))
	if err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_subs`).Scan(&st.Subs); err != nil {
		return st, err
	}
	counts := map[string]int{}
	rows, err := s.db.QueryContext(ctx, `SELECT day, pushes FROM push_daily WHERE day >= ?`, now.In(domain.DisplayZone).AddDate(0, 0, -13).Format("2006-01-02"))
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var d string
		var n int
		if err := rows.Scan(&d, &n); err != nil {
			rows.Close()
			return st, err
		}
		counts[d] = n
	}
	rows.Close()
	today := now.In(domain.DisplayZone).Format("2006-01-02")
	yesterday := now.In(domain.DisplayZone).AddDate(0, 0, -1).Format("2006-01-02")
	for i := 13; i >= 0; i-- {
		d := now.In(domain.DisplayZone).AddDate(0, 0, -i).Format("2006-01-02")
		st.Daily = append(st.Daily, DayCount{Day: d, Count: counts[d]})
		if i < 7 {
			st.Pushes7d += counts[d]
		}
	}
	// 「24 小时」按今天 + 昨天近似（按天存储）
	st.Pushes24h = counts[today] + counts[yesterday]
	top, err := s.db.QueryContext(ctx, `SELECT site_id, product_id, COUNT(*) AS n FROM user_subs GROUP BY site_id, product_id ORDER BY n DESC LIMIT 20`)
	if err != nil {
		return st, err
	}
	defer top.Close()
	st.TopProducts = []ProductFollowers{}
	for top.Next() {
		var p ProductFollowers
		if err := top.Scan(&p.SiteID, &p.ProductID, &p.Followers); err != nil {
			return st, err
		}
		st.TopProducts = append(st.TopProducts, p)
	}
	return st, top.Err()
}

func newUserID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// LoginTelegramUser 按 Telegram ID 取用户，没有则创建；刷新用户名、昵称与登录时间，并清除「已停用 bot」标记。
func (s *Store) LoginTelegramUser(ctx context.Context, tgID int64, username, name string) (domain.User, bool, error) {
	now := time.Now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `INSERT INTO users(id, tg_id, tg_username, name, created_at, last_login_at) VALUES(?, ?, ?, ?, ?, ?)
ON CONFLICT(tg_id) DO NOTHING`, newUserID(), tgID, username, name, now, now)
	if err != nil {
		return domain.User{}, false, err
	}
	created, _ := res.RowsAffected()
	if created == 0 {
		if _, err := s.db.ExecContext(ctx, `UPDATE users SET tg_username=?, name=?, last_login_at=?, tg_blocked=0 WHERE tg_id=?`, username, name, now, tgID); err != nil {
			return domain.User{}, false, err
		}
	}
	user, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE tg_id=?`, tgID))
	return user, created > 0, err
}

// GetUser 按 ID 取用户。
func (s *Store) GetUser(ctx context.Context, id string) (domain.User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE id=?`, id))
}

// UserByTelegramID 按 Telegram ID 取用户。
func (s *Store) UserByTelegramID(ctx context.Context, tgID int64) (domain.User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users WHERE tg_id=?`, tgID))
}

// UserListItem 管理员用户列表的一行。
type UserListItem struct {
	domain.User
	Subs int `json:"subs"`
}

// ListUsers 全部用户（最近登录在前）及其关注数。
func (s *Store) ListUsers(ctx context.Context) ([]UserListItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns+`, (SELECT COUNT(*) FROM user_subs WHERE user_id=users.id) FROM users ORDER BY MAX(last_seen_at, last_login_at) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserListItem{}
	for rows.Next() {
		var item UserListItem
		user, err := scanUser(rows, &item.Subs)
		if err != nil {
			return nil, err
		}
		item.User = user
		out = append(out, item)
	}
	return out, rows.Err()
}

// UserFlag 可单独修改的用户开关。
type UserFlag string

const (
	UserNotify    UserFlag = "notify"
	UserDisabled  UserFlag = "disabled"
	UserTGBlocked UserFlag = "tg_blocked"
)

// SetUserFlag 改一个开关。
func (s *Store) SetUserFlag(ctx context.Context, id string, flag UserFlag, value bool) error {
	switch flag {
	case UserNotify, UserDisabled, UserTGBlocked:
	default:
		return errors.New("unknown user flag")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE users SET `+string(flag)+`=? WHERE id=?`, value, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetTelegramBlocked 按 Telegram ID 标记 / 清除「已停用 bot」。
func (s *Store) SetTelegramBlocked(ctx context.Context, tgID int64, blocked bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET tg_blocked=? WHERE tg_id=?`, blocked, tgID)
	return err
}

// DeleteUser 删除用户及其关注。
func (s *Store) DeleteUser(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_subs WHERE user_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_site_subs WHERE user_id=?`, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// AddUserSub 关注商品（已关注时原样返回）；limit > 0 时超出上限返回 ErrSubLimit。上限检查与插入是同一条语句，
// 并发关注不会越过上限。
func (s *Store) AddUserSub(ctx context.Context, userID, siteID, productID string, limit int) (domain.UserSub, error) {
	const existing = `SELECT id, user_id, site_id, product_id, created_at FROM user_subs WHERE user_id=? AND site_id=? AND product_id=?`
	if sub, err := scanSub(s.db.QueryRowContext(ctx, existing, userID, siteID, productID)); err == nil || !errors.Is(err, ErrNotFound) {
		return sub, err
	}
	if limit <= 0 {
		limit = 1 << 30
	}
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO user_subs(user_id, site_id, product_id, created_at)
SELECT ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM user_subs WHERE user_id=?) < ?
ON CONFLICT(user_id, site_id, product_id) DO NOTHING`, userID, siteID, productID, now.UnixMilli(), userID, limit)
	if err != nil {
		return domain.UserSub{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if sub, err := scanSub(s.db.QueryRowContext(ctx, existing, userID, siteID, productID)); err == nil {
			return sub, nil // followed concurrently
		}
		return domain.UserSub{}, ErrSubLimit
	}
	id, _ := res.LastInsertId()
	return domain.UserSub{ID: id, UserID: userID, SiteID: siteID, ProductID: productID, CreatedAt: now.UTC()}, nil
}

func scanSub(row interface{ Scan(...any) error }) (domain.UserSub, error) {
	var sub domain.UserSub
	var created int64
	err := row.Scan(&sub.ID, &sub.UserID, &sub.SiteID, &sub.ProductID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return sub, ErrNotFound
	}
	sub.CreatedAt = time.UnixMilli(created).UTC()
	return sub, err
}

// RemoveUserSub 取消关注（不存在也不报错）。
func (s *Store) RemoveUserSub(ctx context.Context, userID, siteID, productID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM user_subs WHERE user_id=? AND site_id=? AND product_id=?`, userID, siteID, productID)
	return err
}

// RemoveUserSubByID 按关注 ID 取消（bot 按钮用），只删属于该用户的。
func (s *Store) RemoveUserSubByID(ctx context.Context, userID string, subID int64) (domain.UserSub, error) {
	sub, err := scanSub(s.db.QueryRowContext(ctx, `SELECT id, user_id, site_id, product_id, created_at FROM user_subs WHERE id=? AND user_id=?`, subID, userID))
	if err != nil {
		return sub, err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM user_subs WHERE id=?`, subID)
	return sub, err
}

// ListUserSubs 用户的全部关注（新的在前）。
func (s *Store) ListUserSubs(ctx context.Context, userID string) ([]domain.UserSub, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, user_id, site_id, product_id, created_at FROM user_subs WHERE user_id=? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.UserSub{}
	for rows.Next() {
		sub, err := scanSub(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// SubRecipients 某商品补货时要推送的用户：启用、开着推送、没停用 bot。
func (s *Store) SubRecipients(ctx context.Context, siteID, productID string) ([]domain.SubRecipient, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.id, u.tg_id, s.id FROM user_subs s JOIN users u ON u.id=s.user_id
WHERE s.site_id=? AND s.product_id=? AND u.disabled=0 AND u.notify=1 AND u.tg_blocked=0`, siteID, productID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.SubRecipient{}
	for rows.Next() {
		var r domain.SubRecipient
		if err := rows.Scan(&r.UserID, &r.TelegramID, &r.SubID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SubCounts 各商品被普通用户关注的人数（管理员商品页展示用）。
func (s *Store) SubCounts(ctx context.Context) (map[ProductKey]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT site_id, product_id, COUNT(*) FROM user_subs GROUP BY site_id, product_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[ProductKey]int{}
	for rows.Next() {
		var key ProductKey
		var n int
		if err := rows.Scan(&key.SiteID, &key.ProductID, &n); err != nil {
			return nil, err
		}
		out[key] = n
	}
	return out, rows.Err()
}

// SiteHasFollowers 站点是否有普通用户关注的商品。
func (s *Store) SiteHasFollowers(ctx context.Context, siteID string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM user_subs WHERE site_id=? UNION ALL SELECT 1 FROM user_site_subs WHERE site_id=? LIMIT 1`, siteID, siteID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ---- 站点关注与反馈（v7） ----

// migrateSiteSubsAndFeedback 用户关注整个站点（站点内任一商品补货都推送）；用户经 bot 提交的反馈。
func migrateSiteSubsAndFeedback(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS user_site_subs (
	user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	site_id TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY(user_id, site_id)
);
CREATE INDEX IF NOT EXISTS idx_user_site_subs_site ON user_site_subs(site_id);
CREATE TABLE IF NOT EXISTS feedback (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	tg_id INTEGER NOT NULL,
	tg_username TEXT NOT NULL DEFAULT '',
	name TEXT NOT NULL DEFAULT '',
	user_id TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL DEFAULT '',
	has_media INTEGER NOT NULL DEFAULT 0,
	handled INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_feedback_created ON feedback(created_at)`)
	return err
}

// ToggleSiteSub 关注 / 取消关注整个站点，返回操作后的状态；关注数超过 limit 返回 ErrSubLimit。
func (s *Store) ToggleSiteSub(ctx context.Context, userID, siteID string, limit int) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM user_site_subs WHERE user_id=? AND site_id=?`, userID, siteID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return false, nil
	}
	return true, s.AddSiteSub(ctx, userID, siteID, limit)
}

// AddSiteSub 关注整个站点（已关注不报错）；上限检查与插入是同一条语句。
func (s *Store) AddSiteSub(ctx context.Context, userID, siteID string, limit int) error {
	if limit <= 0 {
		limit = 1 << 30
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO user_site_subs(user_id, site_id, created_at)
SELECT ?, ?, ? WHERE (SELECT COUNT(*) FROM user_site_subs WHERE user_id=?) < ?
ON CONFLICT(user_id, site_id) DO NOTHING`, userID, siteID, time.Now().UnixMilli(), userID, limit)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var one int
		if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM user_site_subs WHERE user_id=? AND site_id=?`, userID, siteID).Scan(&one); err == nil {
			return nil
		}
		return ErrSubLimit
	}
	return nil
}

// RemoveSiteSub 取消关注站点。
func (s *Store) RemoveSiteSub(ctx context.Context, userID, siteID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM user_site_subs WHERE user_id=? AND site_id=?`, userID, siteID)
	return err
}

// UserSiteSubs 用户关注的站点 ID（集合）。
func (s *Store) UserSiteSubs(ctx context.Context, userID string) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT site_id, created_at FROM user_site_subs WHERE user_id=?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = time.UnixMilli(at).UTC()
	}
	return out, rows.Err()
}

// SiteSubRecipients 关注了整个站点、可推送的用户。
func (s *Store) SiteSubRecipients(ctx context.Context, siteID string) ([]domain.SubRecipient, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.id, u.tg_id FROM user_site_subs s JOIN users u ON u.id=s.user_id
WHERE s.site_id=? AND u.disabled=0 AND u.notify=1 AND u.tg_blocked=0`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.SubRecipient{}
	for rows.Next() {
		var r domain.SubRecipient
		if err := rows.Scan(&r.UserID, &r.TelegramID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Feedback 一条用户反馈。
type Feedback struct {
	ID               int64     `json:"id"`
	TelegramID       int64     `json:"telegram_id"`
	TelegramUsername string    `json:"telegram_username,omitempty"`
	Name             string    `json:"name"`
	UserID           string    `json:"user_id,omitempty"`
	Text             string    `json:"text"`
	HasMedia         bool      `json:"has_media"`
	Handled          bool      `json:"handled"`
	CreatedAt        time.Time `json:"created_at"`
}

// AddFeedback 记一条反馈，返回 ID。
func (s *Store) AddFeedback(ctx context.Context, f Feedback) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO feedback(tg_id, tg_username, name, user_id, text, has_media, created_at) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		f.TelegramID, f.TelegramUsername, f.Name, f.UserID, f.Text, f.HasMedia, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// RecentFeedbackCount 某 Telegram 用户在 since 之后提交的反馈数（防刷）。
func (s *Store) RecentFeedbackCount(ctx context.Context, tgID int64, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM feedback WHERE tg_id=? AND created_at >= ?`, tgID, since.UnixMilli()).Scan(&n)
	return n, err
}

// ListFeedback 最近的反馈（新的在前）。
func (s *Store) ListFeedback(ctx context.Context, limit int) ([]Feedback, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, tg_id, tg_username, name, user_id, text, has_media, handled, created_at FROM feedback ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Feedback{}
	for rows.Next() {
		var f Feedback
		var at int64
		if err := rows.Scan(&f.ID, &f.TelegramID, &f.TelegramUsername, &f.Name, &f.UserID, &f.Text, &f.HasMedia, &f.Handled, &at); err != nil {
			return nil, err
		}
		f.CreatedAt = time.UnixMilli(at).UTC()
		out = append(out, f)
	}
	return out, rows.Err()
}

// SetFeedbackHandled 标记反馈已处理 / 未处理。
func (s *Store) SetFeedbackHandled(ctx context.Context, id int64, handled bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE feedback SET handled=? WHERE id=?`, handled, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
