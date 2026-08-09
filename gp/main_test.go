package main

import (
	"io"
	"log"
	"testing"
	"time"
)

func TestEncryptSecretRoundTrip(t *testing.T) {
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i + 1)
	}
	encrypted, err := encryptSecret(secret, "sk-test-secret")
	if err != nil {
		t.Fatalf("encryptSecret: %v", err)
	}
	decrypted, err := decryptSecret(secret, encrypted)
	if err != nil {
		t.Fatalf("decryptSecret: %v", err)
	}
	if decrypted != "sk-test-secret" {
		t.Fatalf("unexpected decrypted value: %q", decrypted)
	}
}

func TestBuildStatusCalculatesConsumption(t *testing.T) {
	store, err := newStore(t.TempDir(), 60, 30)
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	now := time.Now().UTC()
	first := Snapshot{
		CheckedAt:   now.Add(-2 * time.Minute),
		IsAvailable: true,
		Balances: []BalanceInfo{{
			Currency:        "CNY",
			TotalBalance:    "100",
			GrantedBalance:  "10",
			ToppedUpBalance: "90",
		}},
	}
	second := Snapshot{
		CheckedAt:   now.Add(-time.Minute),
		IsAvailable: true,
		Balances: []BalanceInfo{{
			Currency:        "CNY",
			TotalBalance:    "98.25",
			GrantedBalance:  "8.25",
			ToppedUpBalance: "90",
		}},
	}
	if err := store.RecordSuccess(first); err != nil {
		t.Fatalf("RecordSuccess first: %v", err)
	}
	if err := store.RecordSuccess(second); err != nil {
		t.Fatalf("RecordSuccess second: %v", err)
	}
	cfg := defaultConfig()
	location, _ := time.LoadLocation("Asia/Shanghai")
	app, err := newApp(cfg, store, location, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	status := app.buildStatus()
	today := status["today_consumption"].(map[string]string)
	last24h := status["last_24h_consumption"].(map[string]string)
	if today["CNY"] != "1.75" {
		t.Fatalf("today consumption = %q, want 1.75", today["CNY"])
	}
	if last24h["CNY"] != "1.75" {
		t.Fatalf("24h consumption = %q, want 1.75", last24h["CNY"])
	}
}
