package sqlstore_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	livechat "github.com/KevinGong2013/feishu-livechat"
	"github.com/KevinGong2013/feishu-livechat/sqlstore"
)

// stores returns a fresh SQLite store, plus a Postgres one when
// LIVECHAT_TEST_POSTGRES_URL is set (its livechat_ tables are dropped
// first).
func stores(t *testing.T) map[string]*sqlstore.Store {
	t.Helper()
	ctx := context.Background()
	out := map[string]*sqlstore.Store{}

	db, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "livechat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	out["sqlite"] = sqlstore.New(db, sqlstore.SQLite)

	if dsn := os.Getenv("LIVECHAT_TEST_POSTGRES_URL"); dsn != "" {
		pg, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.Close() })
		for _, tbl := range []string{"livechat_messages", "livechat_conversations", "livechat_settings", "livechat_schema_migrations"} {
			if _, err := pg.Exec("DROP TABLE IF EXISTS " + tbl); err != nil {
				t.Fatal(err)
			}
		}
		out["postgres"] = sqlstore.New(pg, sqlstore.Postgres)
	}
	for name, s := range out {
		// Twice: migrations must be idempotent.
		for i := 0; i < 2; i++ {
			if err := s.Migrate(ctx); err != nil {
				t.Fatalf("%s: migrate: %v", name, err)
			}
		}
	}
	return out
}

func msg(convID string, s livechat.Sender, remoteID string) *livechat.Message {
	return &livechat.Message{
		ID:             uuid.Must(uuid.NewV7()).String(),
		ConversationID: convID,
		Sender:         s,
		Blocks:         []livechat.Block{{Type: livechat.BlockText, Text: "hi"}},
		Status:         livechat.StatusSent,
		RemoteID:       remoteID,
		CreatedAt:      time.Now().UTC().Truncate(time.Millisecond),
	}
}

func TestStore(t *testing.T) {
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			t.Run("conversations", func(t *testing.T) { testConversations(t, s) })
			t.Run("messages", func(t *testing.T) { testMessages(t, s) })
			t.Run("unread", func(t *testing.T) { testUnread(t, s) })
		})
	}
}

func testConversations(t *testing.T, s *sqlstore.Store) {
	ctx := context.Background()
	c1, err := s.EnsureConversation(ctx, "user-a", "A")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.EnsureConversation(ctx, "user-a", "A again")
	if err != nil {
		t.Fatal(err)
	}
	if c1.ID != c2.ID || c2.UserName != "A" || c1.RootMessageID != "" {
		t.Fatalf("EnsureConversation must be idempotent: %+v %+v", c1, c2)
	}
	if c1.AIPaused {
		t.Fatal("new conversations must start with ai_paused=false")
	}
	if _, err := s.ConversationByTopic(ctx, "", "om_x"); !errors.Is(err, livechat.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}

	ok, err := s.SetTopic(ctx, c1.ID, "", livechat.Topic{Group: "oc_g", RootMessageID: "om_root"})
	if err != nil || !ok {
		t.Fatalf("SetTopic: %v %v", ok, err)
	}
	if ok, _ := s.SetTopic(ctx, c1.ID, "", livechat.Topic{RootMessageID: "om_other"}); ok {
		t.Fatal("SetTopic must fail when the root changed underneath")
	}
	if ok, _ := s.SetTopic(ctx, c1.ID, "om_root", livechat.Topic{Group: "oc_g", RootMessageID: "om_root", ThreadID: "omt_1"}); !ok {
		t.Fatal("SetTopic with the current root must succeed")
	}
	if c, _ := s.ConversationByID(ctx, c1.ID); c.Topic() != (livechat.Topic{Group: "oc_g", RootMessageID: "om_root", ThreadID: "omt_1"}) {
		t.Fatalf("topic not stored: %+v", c.Topic())
	}
	for _, q := range [][2]string{{"omt_1", ""}, {"", "om_root"}, {"omt_unknown", "om_root"}} {
		c, err := s.ConversationByTopic(ctx, q[0], q[1])
		if err != nil || c.ID != c1.ID {
			t.Fatalf("ConversationByTopic(%q, %q) = %v, %v", q[0], q[1], c, err)
		}
	}
}

func testMessages(t *testing.T, s *sqlstore.Store) {
	ctx := context.Background()
	c, _ := s.EnsureConversation(ctx, "user-m", "M")

	var ids []string
	for i := 0; i < 5; i++ {
		m := msg(c.ID, livechat.SenderUser, "")
		if ok, err := s.InsertMessage(ctx, m); err != nil || !ok {
			t.Fatalf("insert: %v %v", ok, err)
		}
		ids = append(ids, m.ID)
	}

	agent := msg(c.ID, livechat.SenderAgent, "om_agent_1")
	if ok, _ := s.InsertMessage(ctx, agent); !ok {
		t.Fatal("agent message not inserted")
	}
	dup := msg(c.ID, livechat.SenderAgent, "om_agent_1")
	if ok, err := s.InsertMessage(ctx, dup); err != nil || ok {
		t.Fatalf("duplicate remote id must be skipped: %v %v", ok, err)
	}
	ids = append(ids, agent.ID)

	conv, _ := s.ConversationByID(ctx, c.ID)
	if conv.LastSender != livechat.SenderAgent || conv.LastMessageAt.IsZero() {
		t.Fatalf("last message fields not bumped: %+v", conv)
	}

	page, more, err := s.ListMessages(ctx, c.ID, livechat.Query{Limit: 2})
	if err != nil || !more || len(page) != 2 || page[0].ID != ids[4] || page[1].ID != ids[5] {
		t.Fatalf("newest page wrong: more=%v err=%v %v", more, err, idsOf(page))
	}
	page, more, _ = s.ListMessages(ctx, c.ID, livechat.Query{Before: ids[4], Limit: 3})
	if !more || len(page) != 3 || page[0].ID != ids[1] || page[2].ID != ids[3] {
		t.Fatalf("before page wrong: more=%v %v", more, idsOf(page))
	}
	page, more, _ = s.ListMessages(ctx, c.ID, livechat.Query{Before: ids[1], Limit: 3})
	if more || len(page) != 1 || page[0].ID != ids[0] {
		t.Fatalf("oldest page wrong: more=%v %v", more, idsOf(page))
	}
	page, more, _ = s.ListMessages(ctx, c.ID, livechat.Query{After: ids[2], Limit: 2})
	if !more || len(page) != 2 || page[0].ID != ids[3] {
		t.Fatalf("after page wrong: more=%v %v", more, idsOf(page))
	}

	if err := s.UpdateDelivery(ctx, ids[0], livechat.StatusFailed, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateDelivery(ctx, ids[1], livechat.StatusSent, "om_user_1"); err != nil {
		t.Fatal(err)
	}
	page, _, _ = s.ListMessages(ctx, c.ID, livechat.Query{Limit: 100})
	if page[0].Status != livechat.StatusFailed || page[1].RemoteID != "om_user_1" || page[0].Blocks[0].Text != "hi" {
		t.Fatalf("delivery not recorded: %+v %+v", page[0], page[1])
	}

	r, err := s.RecallMessage(ctx, "om_agent_1")
	if err != nil || !r.Recalled || r.ID != agent.ID {
		t.Fatalf("recall: %+v %v", r, err)
	}
	if _, err := s.RecallMessage(ctx, "om_missing"); !errors.Is(err, livechat.ErrNotFound) {
		t.Fatalf("recall of unknown message: %v", err)
	}
}

func testUnread(t *testing.T, s *sqlstore.Store) {
	ctx := context.Background()
	c, _ := s.EnsureConversation(ctx, "user-u", "U")
	other, _ := s.EnsureConversation(ctx, "user-other", "O")

	a1 := msg(c.ID, livechat.SenderAgent, "om_u1")
	u1 := msg(c.ID, livechat.SenderUser, "")
	a2 := msg(c.ID, livechat.SenderAgent, "om_u2")
	a3 := msg(c.ID, livechat.SenderAgent, "om_u3")
	foreign := msg(other.ID, livechat.SenderAgent, "om_f")
	for _, m := range []*livechat.Message{a1, u1, a2, a3, foreign} {
		if _, err := s.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		n, err := s.CountUnread(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 3 {
		t.Fatalf("unread = %d, want 3", n)
	}
	if _, err := s.RecallMessage(ctx, "om_u3"); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 2 {
		t.Fatalf("recalled replies are not unread: got %d", n)
	}
	advanced, old, err := s.MarkRead(ctx, c.ID, u1.ID)
	if err != nil || !advanced || old != "" {
		t.Fatalf("MarkRead u1: advanced=%v old=%q err=%v", advanced, old, err)
	}
	if n := count(); n != 1 {
		t.Fatalf("unread after reading up to u1 = %d, want 1", n)
	}
	if advanced, _, err = s.MarkRead(ctx, c.ID, a1.ID); err != nil || advanced { // backwards: ignored
		t.Fatalf("read pointer moved backwards: advanced=%v err=%v", advanced, err)
	}
	if n := count(); n != 1 {
		t.Fatalf("read pointer moved backwards: %d", n)
	}
	if advanced, _, err = s.MarkRead(ctx, c.ID, foreign.ID); err != nil || advanced { // another conversation's message: ignored
		t.Fatalf("read pointer accepted a foreign message: advanced=%v err=%v", advanced, err)
	}
	if n := count(); n != 1 {
		t.Fatalf("read pointer accepted a foreign message: %d", n)
	}
	advanced, old, err = s.MarkRead(ctx, c.ID, a3.ID)
	if err != nil || !advanced || old != u1.ID {
		t.Fatalf("MarkRead a3: advanced=%v old=%q want %q err=%v", advanced, old, u1.ID, err)
	}
	if n := count(); n != 0 {
		t.Fatalf("unread after reading all = %d", n)
	}
}

func idsOf(ms []*livechat.Message) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

func TestSettings(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			if _, err := s.GetSetting(ctx, "feishu"); !errors.Is(err, livechat.ErrNotFound) {
				t.Fatalf("missing setting: %v", err)
			}
			for _, v := range []string{"v1", "v2"} {
				if err := s.PutSetting(ctx, "feishu", v); err != nil {
					t.Fatal(err)
				}
				if got, err := s.GetSetting(ctx, "feishu"); err != nil || got != v {
					t.Fatalf("GetSetting = %q, %v; want %q", got, err, v)
				}
			}
		})
	}
}

func TestAgentNumber(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			c1, _ := s.EnsureConversation(ctx, "user-1", "1")
			c2, _ := s.EnsureConversation(ctx, "user-2", "2")
			// ou_b replies first (to user-1), then ou_a (to user-2), then ou_b again.
			for i, r := range []struct{ conv, agent string }{{c1.ID, "ou_b"}, {c2.ID, "ou_a"}, {c2.ID, "ou_b"}} {
				m := msg(r.conv, livechat.SenderAgent, fmt.Sprintf("om_%d", i))
				m.AgentID = r.agent
				if _, err := s.InsertMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
				if _, err := s.InsertMessage(ctx, msg(r.conv, livechat.SenderUser, "")); err != nil {
					t.Fatal(err)
				}
			}
			for agent, want := range map[string]int{"ou_b": 1, "ou_a": 2} {
				if n, err := s.AgentNumber(ctx, agent); err != nil || n != want {
					t.Fatalf("AgentNumber(%s) = %d, %v; want %d", agent, n, err, want)
				}
			}
			if _, err := s.AgentNumber(ctx, "ou_never"); !errors.Is(err, livechat.ErrNotFound) {
				t.Fatalf("unknown agent: %v", err)
			}
			names := s.AgentNames("客服 %02d")
			if got := names(ctx, "ou_a"); got != "客服 02" {
				t.Fatalf("AgentNames = %q", got)
			}
			if got := names(ctx, "ou_never"); got != "" {
				t.Fatalf("unknown agent name = %q", got)
			}
		})
	}
}

func setOf(ids []string) map[string]bool {
	out := map[string]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func sameSet(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	g := setOf(got)
	for _, id := range want {
		if !g[id] {
			return false
		}
	}
	return true
}

func TestClaimReadReactions(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			c, _ := s.EnsureConversation(ctx, "user-r", "R")
			other, _ := s.EnsureConversation(ctx, "user-o", "O")

			a1 := msg(c.ID, livechat.SenderAgent, "om_a1")
			user := msg(c.ID, livechat.SenderUser, "om_user")
			recalled := msg(c.ID, livechat.SenderAgent, "om_recalled")
			noRemote := msg(c.ID, livechat.SenderAgent, "")
			a2 := msg(c.ID, livechat.SenderAgent, "om_a2")
			a3 := msg(c.ID, livechat.SenderAgent, "om_a3")
			foreign := msg(other.ID, livechat.SenderAgent, "om_foreign")
			for _, m := range []*livechat.Message{a1, user, recalled, noRemote, a2, a3, foreign} {
				if _, err := s.InsertMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.RecallMessage(ctx, "om_recalled"); err != nil {
				t.Fatal(err)
			}

			// Already-read history (at or below the first floor) is not claimed.
			got, err := s.ClaimReadReactions(ctx, c.ID, a1.ID, a2.ID)
			if err != nil || !sameSet(got, "om_a2") {
				t.Fatalf("first claim = %v, %v; want om_a2", got, err)
			}
			got, err = s.ClaimReadReactions(ctx, c.ID, a1.ID, a2.ID)
			if err != nil || len(got) != 0 {
				t.Fatalf("second claim of the same window = %v, %v", got, err)
			}

			// A released row is claimed again by a later read, together with
			// the new window. The user message, the recalled reply, the reply
			// with no remote id, and the other conversation stay out.
			if err := s.ReleaseReadReactions(ctx, []string{"om_a2"}); err != nil {
				t.Fatal(err)
			}
			got, err = s.ClaimReadReactions(ctx, c.ID, a2.ID, a3.ID)
			if err != nil || !sameSet(got, "om_a2", "om_a3") {
				t.Fatalf("retry claim = %v, %v; want om_a2 and om_a3", got, err)
			}
			if got, err = s.ClaimReadReactions(ctx, other.ID, "", foreign.ID); err != nil || !sameSet(got, "om_foreign") {
				t.Fatalf("other conversation = %v, %v", got, err)
			}
		})
	}
}

func TestClaimReadReactionsRace(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			c, _ := s.EnsureConversation(ctx, "user-race", "R")
			var want []string
			var last string
			for i := 0; i < 8; i++ {
				m := msg(c.ID, livechat.SenderAgent, fmt.Sprintf("om_race_%d", i))
				if _, err := s.InsertMessage(ctx, m); err != nil {
					t.Fatal(err)
				}
				want = append(want, m.RemoteID)
				last = m.ID
			}
			const n = 12
			var wg sync.WaitGroup
			var mu sync.Mutex
			got := map[string]int{}
			errs := make(chan error, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ids, err := s.ClaimReadReactions(ctx, c.ID, "", last)
					if err != nil {
						errs <- err
						return
					}
					mu.Lock()
					for _, id := range ids {
						got[id]++
					}
					mu.Unlock()
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Errorf("claim: %v", err)
			}
			if len(got) != len(want) {
				t.Fatalf("claimed %d ids, want %d (%v)", len(got), len(want), got)
			}
			for _, id := range want {
				if got[id] != 1 {
					t.Fatalf("remote %s claimed %d times", id, got[id])
				}
			}
		})
	}
}

func TestReadReactedColumnAlreadyExists(t *testing.T) {
	ctx := context.Background()
	check := func(t *testing.T, db *sql.DB, s *sqlstore.Store) {
		t.Helper()
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		// The column is already there (a host migration such as apkgo-cloud
		// 062 added it) but this library has not recorded version 2.
		if _, err := db.ExecContext(ctx, `DELETE FROM livechat_schema_migrations WHERE version = 2`); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate with the column already present: %v", err)
		}
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livechat_schema_migrations WHERE version = 2`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("version 2 recorded = %d, %v", n, err)
		}
		var flag int
		if err := db.QueryRowContext(ctx, `SELECT read_reacted FROM livechat_messages LIMIT 1`).Scan(&flag); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("read_reacted column: %v", err)
		}
	}

	db, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "livechat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	check(t, db, sqlstore.New(db, sqlstore.SQLite))

	if dsn := os.Getenv("LIVECHAT_TEST_POSTGRES_URL"); dsn != "" {
		pg, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.Close() })
		for _, tbl := range []string{"livechat_messages", "livechat_conversations", "livechat_settings", "livechat_schema_migrations"} {
			if _, err := pg.Exec("DROP TABLE IF EXISTS " + tbl + " CASCADE"); err != nil {
				t.Fatal(err)
			}
		}
		check(t, pg, sqlstore.New(pg, sqlstore.Postgres))
	}
}

func TestAIPaused(t *testing.T) {
	ctx := context.Background()
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			c, err := s.EnsureConversation(ctx, "user-ai", "AI")
			if err != nil {
				t.Fatal(err)
			}
			if c.AIPaused {
				t.Fatal("default ai_paused must be false")
			}
			if err := s.SetAIPaused(ctx, c.ID, true); err != nil {
				t.Fatal(err)
			}
			got, err := s.ConversationByID(ctx, c.ID)
			if err != nil || !got.AIPaused {
				t.Fatalf("paused: %+v %v", got, err)
			}
			if err := s.SetAIPaused(ctx, c.ID, false); err != nil {
				t.Fatal(err)
			}
			got, err = s.ConversationByUser(ctx, "user-ai")
			if err != nil || got.AIPaused {
				t.Fatalf("resumed: %+v %v", got, err)
			}
			if err := s.SetAIPaused(ctx, "missing", true); !errors.Is(err, livechat.ErrNotFound) {
				t.Fatalf("missing conversation: %v", err)
			}

			m := msg(c.ID, livechat.SenderAgent, "om_ai_card")
			if _, err := s.InsertMessage(ctx, m); err != nil {
				t.Fatal(err)
			}
			found, err := s.MessageByRemoteID(ctx, "om_ai_card")
			if err != nil || found.ID != m.ID {
				t.Fatalf("MessageByRemoteID: %+v %v", found, err)
			}
			if _, err := s.MessageByRemoteID(ctx, "om_missing"); !errors.Is(err, livechat.ErrNotFound) {
				t.Fatalf("missing remote: %v", err)
			}
		})
	}
}

func TestAIPausedMigrationIdempotent(t *testing.T) {
	ctx := context.Background()
	check := func(t *testing.T, db *sql.DB, s *sqlstore.Store) {
		t.Helper()
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("second migrate: %v", err)
		}
		c, err := s.EnsureConversation(ctx, "user-mig", "M")
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.ConversationByID(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		paused := 0
		if got.AIPaused {
			paused = 1
		}
		if paused != 0 {
			t.Fatalf("ai_paused default = %d", paused)
		}

		// Host already added the column, library has not recorded version 3.
		if _, err := db.ExecContext(ctx, `DELETE FROM livechat_schema_migrations WHERE version = 3`); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate with ai_paused already present: %v", err)
		}
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM livechat_schema_migrations WHERE version = 3`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("version 3 recorded = %d, %v", n, err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate after recording version 3: %v", err)
		}
	}

	db, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "livechat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	check(t, db, sqlstore.New(db, sqlstore.SQLite))

	if dsn := os.Getenv("LIVECHAT_TEST_POSTGRES_URL"); dsn != "" {
		pg, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.Close() })
		for _, tbl := range []string{"livechat_messages", "livechat_conversations", "livechat_settings", "livechat_schema_migrations"} {
			if _, err := pg.Exec("DROP TABLE IF EXISTS " + tbl + " CASCADE"); err != nil {
				t.Fatal(err)
			}
		}
		check(t, pg, sqlstore.New(pg, sqlstore.Postgres))
	}
}

func TestAIPausedOnExistingSchema(t *testing.T) {
	ctx := context.Background()
	check := func(t *testing.T, db *sql.DB, d sqlstore.Dialect) {
		t.Helper()
		s := sqlstore.New(db, d)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		c, err := s.EnsureConversation(ctx, "user-old", "Old")
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a database that ran 0001/0002 before ai_paused existed:
		// drop the recorded version and the column, then migrate again.
		if _, err := db.ExecContext(ctx, `DELETE FROM livechat_schema_migrations WHERE version = 3`); err != nil {
			t.Fatal(err)
		}
		if d == sqlstore.Postgres {
			if _, err := db.ExecContext(ctx, `ALTER TABLE livechat_conversations DROP COLUMN IF EXISTS ai_paused`); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := db.ExecContext(ctx, `ALTER TABLE livechat_conversations DROP COLUMN ai_paused`); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate onto existing db: %v", err)
		}
		got, err := s.ConversationByID(ctx, c.ID)
		if err != nil || got.AIPaused {
			t.Fatalf("existing row after adding ai_paused: %+v %v", got, err)
		}
	}

	db, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "livechat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	check(t, db, sqlstore.SQLite)

	if dsn := os.Getenv("LIVECHAT_TEST_POSTGRES_URL"); dsn != "" {
		pg, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.Close() })
		for _, tbl := range []string{"livechat_messages", "livechat_conversations", "livechat_settings", "livechat_schema_migrations"} {
			if _, err := pg.Exec("DROP TABLE IF EXISTS " + tbl + " CASCADE"); err != nil {
				t.Fatal(err)
			}
		}
		check(t, pg, sqlstore.Postgres)
	}
}
