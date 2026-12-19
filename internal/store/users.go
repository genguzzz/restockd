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

const userColumns = `id, tg_id, tg_username, name, notify, disabled, tg_blocked, created_at, last_login_at`

func scanUser(row interface{ Scan(...any) error }) (domain.User, error) {
	var user domain.User
	var created, login int64
	err := row.Scan(&user.ID, &user.TelegramID, &user.TelegramUsername, &user.Name, &user.Notify, &user.Disabled, &user.TelegramBlocked, &created, &login)
	if errors.Is(err, sql.ErrNoRows) {
		return user, ErrNotFound
	}
	user.CreatedAt = time.UnixMilli(created).UTC()
	if login > 0 {
		user.LastLoginAt = time.UnixMilli(login).UTC()
	}
	return user, err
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
	rows, err := s.db.QueryContext(ctx, `SELECT `+userColumns+`, (SELECT COUNT(*) FROM user_subs WHERE user_id=users.id) FROM users ORDER BY last_login_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserListItem{}
	for rows.Next() {
		var item UserListItem
		var created, login int64
		if err := rows.Scan(&item.ID, &item.TelegramID, &item.TelegramUsername, &item.Name, &item.Notify, &item.Disabled, &item.TelegramBlocked, &created, &login, &item.Subs); err != nil {
			return nil, err
		}
		item.CreatedAt = time.UnixMilli(created).UTC()
		if login > 0 {
			item.LastLoginAt = time.UnixMilli(login).UTC()
		}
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
	res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// AddUserSub 关注商品（已关注时原样返回）；limit > 0 时超出上限返回 ErrSubLimit。
func (s *Store) AddUserSub(ctx context.Context, userID, siteID, productID string, limit int) (domain.UserSub, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.UserSub{}, err
	}
	defer tx.Rollback()
	sub, err := scanSub(tx.QueryRowContext(ctx, `SELECT id, user_id, site_id, product_id, created_at FROM user_subs WHERE user_id=? AND site_id=? AND product_id=?`, userID, siteID, productID))
	if err == nil {
		return sub, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return domain.UserSub{}, err
	}
	if limit > 0 {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_subs WHERE user_id=?`, userID).Scan(&count); err != nil {
			return domain.UserSub{}, err
		}
		if count >= limit {
			return domain.UserSub{}, ErrSubLimit
		}
	}
	now := time.Now()
	res, err := tx.ExecContext(ctx, `INSERT INTO user_subs(user_id, site_id, product_id, created_at) VALUES(?, ?, ?, ?)`, userID, siteID, productID, now.UnixMilli())
	if err != nil {
		return domain.UserSub{}, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return domain.UserSub{}, err
	}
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
