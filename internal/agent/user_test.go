package agent_test

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

// addUser puts a user into the database of a server with a password that is
// hashed with few rounds. Under the race detector the tests here would
// otherwise spend a good part of their time on hashing.
func addUser(t *testing.T, path, name, password, kind string) string {
	t.Helper()
	const rounds = 10000 // the least that is accepted
	salt := []byte("salt-of-the-tests")
	key, err := pbkdf2.Key(sha256.New, password, salt, rounds, 32)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := store.NewID("ten")
	if _, err = db.Exec(`INSERT INTO tenants(id,name,username,password_hash,user_kind,max_devices,created_at) VALUES(?,?,?,?,?,3,?)`,
		id, name, name, fmt.Sprintf("pbkdf2_sha256$%d$%x$%x", rounds, salt, key), kind, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	return id
}
