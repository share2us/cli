//go:build e2e_staging

// Command seed makes one logged-in CLI device for the Secure ShareNet rotation E2E on
// STAGING without a browser: it writes <home>/.config/share2us/credentials.json (real
// X25519 device key, s2s_ token) and prints the SQL that creates the matching account,
// user and device session. Never point this at production.
//
//	go run -tags e2e_staging ./develop/e2e-secure-rotation/seed -home DIR -email E -api URL
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	clicore "github.com/share2us/cli-core"
)

const proPlanID = "00000000-0000-0000-0000-0000000000f4"

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func main() {
	home := flag.String("home", "", "device home dir (credentials go under <home>/.config/share2us)")
	email := flag.String("email", "", "account email (use *@example.test)")
	api := flag.String("api", "http://api:8080", "api_base as seen from the device container")
	name := flag.String("name", "E2E rotation device", "device name")
	account := flag.String("account", "", "existing account id (adds a device to it) instead of creating one")
	flag.Parse()
	if *home == "" || *email == "" {
		fmt.Fprintln(os.Stderr, "need -home and -email")
		os.Exit(2)
	}
	kp, err := clicore.NewDeviceKeyPair()
	if err != nil {
		panic(err)
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token := "s2s_" + hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	sessionID, userID, accountID := uuid(), uuid(), *account
	create := accountID == ""
	if create {
		accountID = uuid()
	}
	cred := clicore.Credential{
		SchemaVersion: 1, APIBase: *api, Token: token, Email: *email, AccountID: accountID,
		DeviceSessionID: sessionID, DevicePublicKey: kp.PublicKey, DevicePrivateKey: kp.PrivateKey,
	}
	dir := filepath.Join(*home, ".config", "share2us")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		panic(err)
	}
	b, _ := json.MarshalIndent(cred, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "credentials.json"), b, 0o600); err != nil {
		panic(err)
	}
	if create {
		fmt.Printf("INSERT INTO accounts (id, type, plan_id) VALUES ('%s','personal','%s');\n", accountID, proPlanID)
		fmt.Printf("INSERT INTO users (id, firebase_uid, email, account_id, username, onboarded_at) VALUES ('%s','e2e-%s','%s','%s','%s',now());\n",
			userID, userID, *email, accountID, "e2e"+userID[:8])
	} else {
		fmt.Printf("-- device added to existing account %s\n", accountID)
	}
	fmt.Printf("INSERT INTO device_sessions (id, user_id, device_name, credential_hash, scopes, expires_at, client_type, public_key) "+
		"VALUES ('%s',(SELECT id FROM users WHERE account_id='%s' ORDER BY created_at LIMIT 1),'%s','%s',ARRAY['shares.read','shares.create','shares.revoke','shares.extend','usage.read','account.read']::text[],now()+interval '2 days','cli','%s');\n",
		sessionID, accountID, *name, hex.EncodeToString(sum[:]), kp.PublicKey)
	fmt.Fprintf(os.Stderr, "account=%s session=%s\n", accountID, sessionID)
}
