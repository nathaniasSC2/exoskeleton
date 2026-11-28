package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestFactDedupeIgnoresCaseAndPunctuation(t *testing.T) {
	st := open(t)
	id, dup, err := st.SaveFact(Fact{Person: "alex", Text: "Alex likes Ella Fitzgerald."})
	if err != nil || dup {
		t.Fatalf("first save: %v %v", dup, err)
	}
	again, dup, _ := st.SaveFact(Fact{Person: "alex", Text: "  alex likes ella fitzgerald "})
	if !dup || again != id {
		t.Fatalf("same words saved twice: id %d dup %v", again, dup)
	}
	// One word different is a different fact (two calls vs three calls).
	if _, dup, _ := st.SaveFact(Fact{Person: "alex", Text: "Alex likes Ella Fitzgerald and Nina Simone."}); dup {
		t.Fatal("a different fact was taken for a duplicate")
	}
	if _, dup, _ := st.SaveFact(Fact{Person: "sam", Text: "Alex likes Ella Fitzgerald."}); dup {
		t.Fatal("another person's fact counted as a duplicate")
	}
}

func TestSearchFactsSkipsExpiredAndPrefersNewer(t *testing.T) {
	st := open(t)
	now := time.Now().Unix()
	day := int64(86400)
	old, _, _ := st.SaveFact(Fact{Person: "alex", Text: "Alex holds two ACME December calls and plans to sell them", AsOf: now - 120*day})
	newer, _, _ := st.SaveFact(Fact{Person: "alex", Text: "Alex sold his ACME shares and still holds the December calls", AsOf: now - 2*day})
	gone, _, _ := st.SaveFact(Fact{Person: "alex", Text: "Alex has a ACME call interview Monday", AsOf: now - 10*day, Expires: now - day})
	pinned, _, _ := st.SaveFact(Fact{Person: "alex", Text: "Alex is a long-time ACME investor", Pinned: true})

	got, err := st.SearchFacts("alex", "what ACME calls does he hold", 5)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int64]int{}
	for i, f := range got {
		ids[f.ID] = i
	}
	if _, ok := ids[gone]; ok {
		t.Error("an expired fact was served as context")
	}
	if _, ok := ids[pinned]; ok {
		t.Error("a pinned fact came back from context search")
	}
	if ids[newer] > ids[old] {
		t.Errorf("the 120-day-old fact outranked the newer one: %+v", got)
	}

	all, _ := st.FindFacts("alex", "ACME interview", 10, FactQuery{Expired: true, Pinned: true})
	seen := map[int64]bool{}
	for _, f := range all {
		seen[f.ID] = true
		if f.ID == gone && !f.Expired(time.Now()) {
			t.Error("Expired() false for a fact past its expiry")
		}
	}
	if !seen[gone] || !seen[pinned] {
		t.Errorf("FindFacts with Expired+Pinned missed some: %+v", all)
	}
}

func TestUpdateFact(t *testing.T) {
	st := open(t)
	now := time.Now().Unix()
	a, _, _ := st.SaveFact(Fact{Person: "alex", Text: "Alex likes Ella Fitzgerald", AsOf: now - 30*86400})
	b, _, _ := st.SaveFact(Fact{Person: "alex", Text: "Alex walks with Podcasts"})
	text := "Alex likes Ella Fitzgerald and Nina Simone and walks with Podcasts"
	if err := st.UpdateFact("alex", a, FactUpdate{Text: &text}); err != nil {
		t.Fatal(err)
	}
	f, err := st.Fact("alex", a)
	if err != nil || f.Text != text || f.Updated == 0 || f.AsOf < now {
		t.Fatalf("after update: %+v %v", f, err)
	}
	// The FTS index follows the new text.
	if got, _ := st.SearchFacts("alex", "Nina Simone", 3); len(got) == 0 || got[0].ID != a {
		t.Fatalf("search after update: %+v", got)
	}
	// Rewriting one fact into another's words is refused.
	same := "alex walks with podcasts."
	if err := st.UpdateFact("alex", a, FactUpdate{Text: &same}); err == nil {
		t.Error("update into a duplicate was allowed")
	}
	exp := now + 86400
	if err := st.UpdateFact("alex", b, FactUpdate{Expires: &exp}); err != nil {
		t.Fatal(err)
	}
	if f, _ := st.Fact("alex", b); f.Expires != exp || f.Text != "Alex walks with Podcasts" {
		t.Fatalf("expiry-only update: %+v", f)
	}
	if err := st.UpdateFact("sam", b, FactUpdate{Expires: &exp}); err == nil {
		t.Error("updated another person's fact")
	}
}

func TestFactMigrationBackfillsAsOf(t *testing.T) {
	// A database from before facts had dates.
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE facts (id INTEGER PRIMARY KEY, person TEXT NOT NULL, text TEXT NOT NULL,
		pinned INTEGER NOT NULL DEFAULT 0, source TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL);
		INSERT INTO facts(person,text,created) VALUES('alex','old fact',1000)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.DB.Close()
	fs, _ := st.Facts("alex", false)
	if len(fs) != 1 || fs[0].AsOf != 1000 || fs[0].Expires != 0 {
		t.Fatalf("as_of not backfilled: %+v", fs)
	}
}
