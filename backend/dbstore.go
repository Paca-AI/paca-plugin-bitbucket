package main

import (
	"fmt"
	"time"

	plugin "github.com/Paca-AI/plugin-sdk-go"
)

// sqlExecutor is the part of *plugin.DB the store uses.
type sqlExecutor interface {
	Query(sql string, params ...any) (*plugin.DBQueryResult, error)
	Exec(sql string, params ...any) (int64, error)
}

type dbStore struct {
	p  *bitbucketPlugin
	db sqlExecutor
}

func newDBStore(p *bitbucketPlugin) dbStore { return dbStore{p: p, db: p.db} }

func nowStr() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s dbStore) loadIdentity(id string) (identityRecord, error) {
	r, err := s.db.Query(`SELECT id, email, token_enc, read_token_enc, webhook_secret_enc, handle, display_name, account_id, account_uuid, workspace, repo_slug, expires_at FROM bitbucket_identities WHERE id = $1`, id)
	if err != nil {
		return identityRecord{}, err
	}
	if len(r.Rows) == 0 {
		return identityRecord{}, errNoSuchIdentity
	}
	sc := newRowScanner(r.Columns, r.Rows[0])
	open := func(col string) (string, error) {
		enc := sc.str(col)
		if enc == "" {
			return "", nil
		}
		v, err := s.p.decrypt(enc)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %v", errUndecryptable, col, err)
		}
		return v, nil
	}
	rec := identityRecord{
		ID: sc.str("id"), Email: sc.str("email"), Handle: sc.str("handle"), Name: sc.str("display_name"),
		AccountID: sc.str("account_id"), UUID: sc.str("account_uuid"),
		Workspace: sc.str("workspace"), Repo: sc.str("repo_slug"),
	}
	if rec.Token, err = open("token_enc"); err != nil {
		return identityRecord{}, err
	}
	if rec.ReadToken, err = open("read_token_enc"); err != nil {
		return identityRecord{}, err
	}
	if rec.WebhookSecret, err = open("webhook_secret_enc"); err != nil {
		return identityRecord{}, err
	}
	if exp := sc.str("expires_at"); exp != "" {
		if t, perr := time.Parse(time.RFC3339Nano, exp); perr == nil {
			rec.ExpiresAt = t
		}
	}
	return rec, nil
}

func (s dbStore) createIdentity(x identityRecord) (string, error) {
	var sealed [3]string
	for i, v := range []string{x.Token, x.ReadToken, x.WebhookSecret} {
		if v == "" {
			continue
		}
		enc, err := s.p.encrypt(v)
		if err != nil {
			return "", err
		}
		sealed[i] = enc
	}
	var expires any
	if !x.ExpiresAt.IsZero() {
		expires = x.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	now := nowStr()
	r, err := s.db.Query(`
		INSERT INTO bitbucket_identities (email, token_enc, read_token_enc, webhook_secret_enc, handle, display_name, account_id, account_uuid, workspace, repo_slug, expires_at, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12) RETURNING id`,
		x.Email, sealed[0], sealed[1], sealed[2], x.Handle, x.Name, x.AccountID, x.UUID, x.Workspace, x.Repo, expires, now)
	if err != nil {
		return "", err
	}
	if len(r.Rows) == 0 {
		return "", errNoSuchIdentity
	}
	return newRowScanner(r.Columns, r.Rows[0]).str("id"), nil
}

func (s dbStore) deleteIdentity(id string) error {
	_, err := s.db.Exec(`DELETE FROM bitbucket_identities WHERE id = $1`, id)
	return err
}

func (s dbStore) saveAccount(id, accountID, uuid string) error {
	_, err := s.db.Exec(`UPDATE bitbucket_identities SET account_id = $2, account_uuid = $3, updated_at = $4 WHERE id = $1 AND account_id = '' AND account_uuid = ''`,
		id, accountID, uuid, nowStr())
	return err
}

func (s dbStore) saveSetup(x setupSession) error {
	_, err := s.db.Exec(`INSERT INTO bitbucket_setup_sessions (state, scope, expires_at, created_at) VALUES ($1,$2,$3,$4)`,
		x.State, x.Scope, x.ExpiresAt.UTC().Format(time.RFC3339Nano), nowStr())
	return err
}

func (s dbStore) loadSetup(state string) (setupSession, error) {
	r, err := s.db.Query(`SELECT state, scope, completed_at, expires_at FROM bitbucket_setup_sessions WHERE state = $1`, state)
	if err != nil {
		return setupSession{}, err
	}
	if len(r.Rows) == 0 {
		return setupSession{}, errNoSuchSetup
	}
	sc := newRowScanner(r.Columns, r.Rows[0])
	exp, _ := time.Parse(time.RFC3339Nano, sc.str("expires_at"))
	return setupSession{State: sc.str("state"), Scope: sc.str("scope"), Completed: sc.strPtr("completed_at") != nil, ExpiresAt: exp}, nil
}

func (s dbStore) claimSetup(state string) (bool, error) {
	n, err := s.db.Exec(`UPDATE bitbucket_setup_sessions SET completed_at = $2 WHERE state = $1 AND completed_at IS NULL`, state, nowStr())
	return n == 1, err
}

func (s dbStore) loadSnapshot(identityID, repo string, number int64) (snapshotRow, bool, error) {
	r, err := s.db.Query(`SELECT delivery_id, current_state, previous_state FROM bitbucket_pr_snapshots WHERE identity_id = $1 AND repo = $2 AND number = $3`,
		identityID, repo, number)
	if err != nil || len(r.Rows) == 0 {
		return snapshotRow{}, false, err
	}
	sc := newRowScanner(r.Columns, r.Rows[0])
	return snapshotRow{DeliveryID: sc.str("delivery_id"), Current: sc.str("current_state"), Previous: sc.str("previous_state")}, true, nil
}

func (s dbStore) saveSnapshot(identityID, repo string, number int64, row snapshotRow) error {
	_, err := s.db.Exec(`
		INSERT INTO bitbucket_pr_snapshots (identity_id, repo, number, delivery_id, current_state, previous_state, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (identity_id, repo, number) DO UPDATE SET
			delivery_id = EXCLUDED.delivery_id, current_state = EXCLUDED.current_state,
			previous_state = EXCLUDED.previous_state, updated_at = EXCLUDED.updated_at`,
		identityID, repo, number, row.DeliveryID, row.Current, row.Previous, nowStr())
	return err
}

var _ spiStore = dbStore{}
