package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	plugin "github.com/Paca-AI/plugin-sdk-go"
)

// recordingSQL answers SELECTs on bitbucket_identities with the row the last
// INSERT wrote, so a column the store forgets to write or read is noticed.
type recordingSQL struct{ row map[string]any }

func (r *recordingSQL) Exec(sql string, _ ...any) (int64, error) {
	return 0, fmt.Errorf("unexpected exec %q", sql)
}

func (r *recordingSQL) Query(sql string, params ...any) (*plugin.DBQueryResult, error) {
	if strings.Contains(sql, "INSERT") {
		list := sql[strings.Index(sql, "(")+1 : strings.Index(sql, ")")]
		r.row = map[string]any{"id": "row-1"}
		for i, c := range strings.Split(list, ",") {
			r.row[strings.TrimSpace(c)] = params[min(i, len(params)-1)]
		}
		return &plugin.DBQueryResult{Columns: []string{"id"}, Rows: [][]any{{"row-1"}}}, nil
	}
	cols := strings.Split(sql[len("SELECT "):strings.Index(sql, " FROM")], ",")
	row := make([]any, len(cols))
	for i := range cols {
		cols[i] = strings.TrimSpace(cols[i])
		v, ok := r.row[cols[i]]
		if !ok {
			return nil, fmt.Errorf("column %s was never written", cols[i])
		}
		row[i] = v
	}
	return &plugin.DBQueryResult{Columns: cols, Rows: [][]any{row}}, nil
}

type mapConfig map[string]string

func (m mapConfig) Get(k string) (string, bool) { v, ok := m[k]; return v, ok }

func TestIdentityRoundTripsThroughTheDatabaseEncrypted(t *testing.T) {
	cfg := plugin.NewContextForTest(nil, nil, nil, nil, mapConfig{"ENCRYPTION_KEY": strings.Repeat("ab", 32)}, nil).Config()
	sql := &recordingSQL{}
	s := dbStore{p: &bitbucketPlugin{cfg: cfg}, db: sql}
	want := seededIdentity()
	want.ID, want.Email, want.Repo = "", fakeEmail, "web"
	want.ExpiresAt = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	id, err := s.createIdentity(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"token_enc", "read_token_enc", "webhook_secret_enc"} {
		if v := sql.row[col].(string); v == "" || strings.Contains(v, "secret") {
			t.Errorf("%s is not encrypted: %q", col, v)
		}
	}
	got, err := s.loadIdentity(id)
	if err != nil {
		t.Fatal(err)
	}
	want.ID = id
	if got != want {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}
