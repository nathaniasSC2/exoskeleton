package store

import (
	"fmt"
	"strings"
	"time"
)

// ---- facts ----

// Fact is one durable thing the assistant knows about a person. AsOf is when
// it was true (the save time unless the saver said otherwise); Expires, when
// set, is when it stops being served as context (an interview that's passed,
// a position that's been closed). Expired facts stay in the table: recall
// still finds them, marked, and the dashboard shows them.
type Fact struct {
	ID           int64
	Person, Text string
	Pinned       bool
	Source       string
	Created      int64
	AsOf         int64
	Expires      int64 // 0 = never
	Updated      int64 // last update_fact; 0 = never updated
}

// Expired reports whether the fact is past its expiry at now.
func (f Fact) Expired(now time.Time) bool { return f.Expires > 0 && now.Unix() >= f.Expires }

const factCols = `f.id,f.person,f.text,f.pinned,f.source,f.created,f.as_of,f.expires,f.updated`

func scanFacts(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]Fact, error) {
	var out []Fact
	for rows.Next() {
		var f Fact
		if err := rows.Scan(&f.ID, &f.Person, &f.Text, &f.Pinned, &f.Source, &f.Created, &f.AsOf, &f.Expires, &f.Updated); err != nil {
			return out, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// AddFact saves a fact as of now with no expiry (the dashboard's add).
func (s *Store) AddFact(person, text string, pinned bool, source string) (int64, error) {
	id, _, err := s.SaveFact(Fact{Person: person, Text: text, Pinned: pinned, Source: source})
	return id, err
}

// SaveFact stores a new fact. One that says the same as a saved fact (same
// words, ignoring case, punctuation and spacing) isn't stored twice: it
// returns that fact's id with dup=true. A zero AsOf means now.
func (s *Store) SaveFact(f Fact) (id int64, dup bool, err error) {
	f.Text = strings.TrimSpace(f.Text)
	if f.Text == "" {
		return 0, false, fmt.Errorf("empty fact")
	}
	if id := s.sameFact(f.Person, f.Text, 0); id > 0 {
		return id, true, nil
	}
	if f.AsOf == 0 {
		f.AsOf = now()
	}
	res, err := s.DB.Exec(`INSERT INTO facts(person,text,pinned,source,created,as_of,expires) VALUES(?,?,?,?,?,?,?)`,
		f.Person, f.Text, f.Pinned, f.Source, now(), f.AsOf, f.Expires)
	if err != nil {
		return 0, false, err
	}
	id, err = res.LastInsertId()
	return id, false, err
}

// sameFact finds a saved fact (other than except) whose words match text's.
// Exact-text matching let "Alex likes X." and "alex likes X" both in.
func (s *Store) sameFact(person, text string, except int64) int64 {
	want := normFact(text)
	rows, err := s.DB.Query(`SELECT id,text FROM facts WHERE person=? AND id<>?`, person, except)
	if err != nil {
		return 0
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var t string
		if rows.Scan(&id, &t) == nil && normFact(t) == want {
			return id
		}
	}
	return 0
}

// normFact is a fact's words: lower case, letters and digits only, single spaces.
func normFact(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r > 127)
	}), " ")
}

// FactUpdate is what update_fact changes; nil fields stay as they are.
type FactUpdate struct {
	Text    *string
	AsOf    *int64 // nil with a new Text: now (the fact is restated today)
	Expires *int64 // 0 clears the expiry
}

// UpdateFact rewrites a fact in place (the id stays), so a changed or merged
// fact replaces the old one instead of sitting next to it.
func (s *Store) UpdateFact(person string, id int64, u FactUpdate) error {
	var f Fact
	err := s.DB.QueryRow(`SELECT text,as_of,expires FROM facts WHERE id=? AND person=?`, id, person).Scan(&f.Text, &f.AsOf, &f.Expires)
	if err != nil {
		return fmt.Errorf("no fact %d", id)
	}
	if u.Text != nil {
		t := strings.TrimSpace(*u.Text)
		if t == "" {
			return fmt.Errorf("empty fact (use forget to delete one)")
		}
		if other := s.sameFact(person, t, id); other > 0 {
			return fmt.Errorf("fact %d already says that; forget one of them instead", other)
		}
		f.Text = t
		if u.AsOf == nil {
			f.AsOf = now()
		}
	}
	if u.AsOf != nil {
		f.AsOf = *u.AsOf
	}
	if u.Expires != nil {
		f.Expires = *u.Expires
	}
	_, err = s.DB.Exec(`UPDATE facts SET text=?, as_of=?, expires=?, updated=? WHERE id=? AND person=?`, f.Text, f.AsOf, f.Expires, now(), id, person)
	return err
}

func (s *Store) DeleteFact(person string, id int64) bool {
	res, _ := s.DB.Exec(`DELETE FROM facts WHERE id=? AND person=?`, id, person)
	n, _ := res.RowsAffected()
	return n > 0
}

func (s *Store) PinFact(id int64, pinned bool) {
	s.DB.Exec(`UPDATE facts SET pinned=? WHERE id=?`, pinned, id)
}

// Fact returns one fact.
func (s *Store) Fact(person string, id int64) (Fact, error) {
	rows, err := s.DB.Query(`SELECT `+factCols+` FROM facts f WHERE f.id=? AND f.person=?`, id, person)
	if err != nil {
		return Fact{}, err
	}
	defer rows.Close()
	fs, err := scanFacts(rows)
	if err != nil || len(fs) == 0 {
		return Fact{}, fmt.Errorf("no fact %d", id)
	}
	return fs[0], nil
}

// Facts lists a person's facts, expired ones included (callers that build
// context skip those with Fact.Expired).
func (s *Store) Facts(person string, pinnedOnly bool) ([]Fact, error) {
	q := `SELECT ` + factCols + ` FROM facts f WHERE f.person=?`
	if pinnedOnly {
		q += ` AND f.pinned=1`
	}
	rows, err := s.DB.Query(q+` ORDER BY f.pinned DESC, f.id LIMIT 500`, person)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFacts(rows)
}

// FactQuery widens a fact search.
type FactQuery struct {
	Pinned  bool  // include pinned facts (they're always in the prompt, so context search leaves them out)
	Expired bool  // include facts past their expiry
	Except  int64 // leave this fact out (the one just saved)
	Now     int64 // the time to judge age and expiry by; 0 = now
}

// factHalfLife is how much age weighs in fact search: a fact this old ranks
// as if it matched half as well as the same fact saved today. Without it a
// stale plan outranked the newer fact that replaced it whenever it happened
// to share more words with the question.
const factHalfLife = 90 * 24 * 3600

// SearchFacts returns unpinned, unexpired facts relevant to text, best first
// (pinned ones are always in the prompt).
func (s *Store) SearchFacts(person, text string, limit int) ([]Fact, error) {
	return s.FindFacts(person, text, limit, FactQuery{})
}

// FindFacts is fact search: full-text relevance, weighted toward newer facts
// (by as_of; see factHalfLife).
func (s *Store) FindFacts(person, text string, limit int, o FactQuery) ([]Fact, error) {
	q := ftsQuery(text)
	if q == "" {
		return nil, nil
	}
	at := o.Now
	if at == 0 {
		at = now()
	}
	where := ``
	args := []any{q, person, o.Except}
	if !o.Pinned {
		where += ` AND f.pinned=0`
	}
	if !o.Expired {
		where += ` AND (f.expires=0 OR f.expires>?)`
		args = append(args, at)
	}
	args = append(args, at, limit)
	// bm25 is negative, more negative for a better match; dividing by
	// 1 + age/half-life pulls older facts toward zero.
	rows, err := s.DB.Query(`SELECT `+factCols+` FROM facts_fts x JOIN facts f ON f.id=x.rowid
		WHERE facts_fts MATCH ? AND f.person=? AND f.id<>?`+where+`
		ORDER BY bm25(facts_fts) / (1.0 + max(0, ? - f.as_of) / `+fmt.Sprint(factHalfLife)+`.0) LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFacts(rows)
}
