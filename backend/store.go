package main

import (
	"errors"
	"time"
)

// spiStore is what the provider needs persisted. dbStore is the production
// implementation; tests use an in-memory one. Secrets are encrypted and
// decrypted by the store, never by callers.
type spiStore interface {
	loadIdentity(id string) (identityRecord, error)
	createIdentity(r identityRecord) (id string, err error)
	deleteIdentity(id string) error
	// saveAccount records the account a token acts as, when it was not known at
	// setup. It only fills a blank.
	saveAccount(id, accountID, uuid string) error

	saveSetup(s setupSession) error
	loadSetup(state string) (setupSession, error)
	// claimSetup marks the setup completed and reports whether this call did it.
	claimSetup(state string) (bool, error)

	loadSnapshot(identityID, repo string, number int64) (snapshotRow, bool, error)
	saveSnapshot(identityID, repo string, number int64, row snapshotRow) error
}

var (
	errNoSuchIdentity = errors.New("bitbucket identity not found")
	errNoSuchSetup    = errors.New("setup session not found")
	// errUndecryptable is a stored secret the instance key does not open.
	errUndecryptable = errors.New("bitbucket identity secret cannot be decrypted")
)

// identityRecord is one connection.
type identityRecord struct {
	ID    string // row id; the SPI IdentityRef.ID
	Email string // set for API tokens, empty for access tokens
	Token string
	// ReadToken, when set, is handed out instead of Token for read-only git use.
	ReadToken     string
	WebhookSecret string
	Handle        string
	Name          string
	AccountID     string
	UUID          string
	Workspace     string // limit, or ""
	Repo          string // repository slug limit, or ""
	ExpiresAt     time.Time
}

type setupSession struct {
	State     string
	Scope     string
	Completed bool
	ExpiresAt time.Time
}

// snapshotRow holds the last two states of a pull request (JSON).
type snapshotRow struct {
	DeliveryID string
	Current    string
	Previous   string
}
