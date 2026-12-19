package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestUsersAndSubscriptions(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	alice, created, err := st.LoginTelegramUser(ctx, 42, "alice", "Alice")
	if err != nil || !created || !alice.Notify || alice.Disabled {
		t.Fatalf("create: %+v %v %v", alice, created, err)
	}
	again, created, err := st.LoginTelegramUser(ctx, 42, "alice2", "Alice B")
	if err != nil || created || again.ID != alice.ID || again.TelegramUsername != "alice2" {
		t.Fatalf("relogin keeps the id: %+v %v %v", again, created, err)
	}
	bob, _, _ := st.LoginTelegramUser(ctx, 43, "", "Bob")
	if _, err := st.AddUserSub(ctx, alice.ID, "s1", "p1", 2); err != nil {
		t.Fatal(err)
	}
	if sub, err := st.AddUserSub(ctx, alice.ID, "s1", "p1", 2); err != nil || sub.ProductID != "p1" {
		t.Fatalf("duplicate follow is idempotent: %v", err)
	}
	if _, err := st.AddUserSub(ctx, alice.ID, "s1", "p2", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddUserSub(ctx, alice.ID, "s1", "p3", 2); !errors.Is(err, ErrSubLimit) {
		t.Fatalf("limit: %v", err)
	}
	bobSub, _ := st.AddUserSub(ctx, bob.ID, "s1", "p1", 0)
	recipients, err := st.SubRecipients(ctx, "s1", "p1")
	if err != nil || len(recipients) != 2 {
		t.Fatalf("recipients: %v %v", recipients, err)
	}
	_ = st.SetUserFlag(ctx, alice.ID, UserNotify, false)
	_ = st.SetTelegramBlocked(ctx, 43, true)
	if recipients, _ := st.SubRecipients(ctx, "s1", "p1"); len(recipients) != 0 {
		t.Fatalf("muted / blocked users get nothing: %v", recipients)
	}
	if _, err := st.RemoveUserSubByID(ctx, alice.ID, bobSub.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cannot remove another user's subscription: %v", err)
	}
	counts, _ := st.SubCounts(ctx)
	if counts[ProductKey{SiteID: "s1", ProductID: "p1"}] != 2 {
		t.Fatalf("counts: %v", counts)
	}
	if err := st.DeleteUser(ctx, alice.ID); err != nil {
		t.Fatal(err)
	}
	if subs, _ := st.ListUserSubs(ctx, alice.ID); len(subs) != 0 {
		t.Fatalf("subs deleted with the user: %v", subs)
	}
	users, _ := st.ListUsers(ctx)
	if len(users) != 1 || users[0].Subs != 1 {
		t.Fatalf("list: %+v", users)
	}
}
