//go:build zalo_probe

package connector

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestProbeLiveAccount(t *testing.T) {
	dbPath := os.Getenv("ZALO_PROBE_DB")
	if dbPath == "" {
		t.Skip("ZALO_PROBE_DB is not set")
	}
	db, err := sql.Open("sqlite3", dbPath+"?immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var raw string
	if err := db.QueryRow(`SELECT metadata FROM user_login LIMIT 1`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var meta UserLoginMetadata
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.SessionMetadata == nil {
		t.Fatal("stored session metadata is nil")
	}
	session, err := OpenLiveSession(context.Background(), meta.SessionMetadata)
	if err != nil {
		t.Fatal(err)
	}
	account, err := session.Account(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if live, ok := session.(*liveSession); ok {
		live.mu.RLock()
		host := firstOr(live.meta.ServiceMap.Profile, defaultProfileServiceHost)
		secret := append([]byte(nil), live.secret...)
		imei := live.meta.IMEI
		live.mu.RUnlock()
		_ = secret
		candidates := []struct {
			path    string
			payload map[string]any
		}{
			{"/api/social/profile/avatar-url", map[string]any{"friend_ids": []string{account.UserID}, "avatar_size": 240, "srcReq": -1}},
			{"/api/social/profile/avatar-url", map[string]any{"friend_ids": []string{account.UserID + "_0"}, "avatar_size": 240, "srcReq": -1}},
			{"/api/social/profile/avatar-url", map[string]any{"friend_ids": account.UserID, "avatar_size": 240, "srcReq": -1}},
			{"/api/social/profile/avatar", map[string]any{"fid": account.UserID, "imei": imei}},
		}
		for _, candidate := range candidates {
			response, callErr := live.encryptedRequest(context.Background(), "GET", host, candidate.path, candidate.payload)
			if callErr != nil {
				fmt.Printf("avatar_probe path=%s error=%q\n", candidate.path, callErr.Error())
				continue
			}
			fmt.Printf("avatar_probe path=%s code=%d data_keys=%v\n", candidate.path, responseCode(response), mapKeys(responseData(response)))
		}
	}
}
