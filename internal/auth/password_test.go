package auth

import (
	"context"
	"strings"
	"testing"
)

func testPasswordManager(t *testing.T) *PasswordManager {
	t.Helper()
	manager, err := NewPasswordManager(PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestPasswordHashVerifyAndRehash(t *testing.T) {
	manager := testPasswordManager(t)
	ctx := context.Background()
	first, err := manager.Hash(ctx, "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Hash(ctx, "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("Hash() reused a salt and digest")
	}
	if !strings.HasPrefix(first, "$argon2id$v=19$m=8192,t=1,p=1$") {
		t.Fatalf("hash has wrong algorithm/parameters: %q", first)
	}
	valid, err := manager.Verify(ctx, first, "correct horse battery staple")
	if err != nil || !valid {
		t.Fatalf("Verify(correct) = %v, %v", valid, err)
	}
	valid, err = manager.Verify(ctx, first, "wrong horse battery staple")
	if err != nil || valid {
		t.Fatalf("Verify(wrong) = %v, %v; want false, nil", valid, err)
	}
	if needs, err := manager.NeedsRehash(first); err != nil || needs {
		t.Fatalf("NeedsRehash(current) = %v, %v", needs, err)
	}
	other, err := NewPasswordManager(PasswordParams{MemoryKiB: 8 * 1024, Iterations: 2, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if needs, err := other.NeedsRehash(first); err != nil || !needs {
		t.Fatalf("NeedsRehash(old) = %v, %v; want true, nil", needs, err)
	}
}

func TestPasswordHashRejectsWeakAndOversizedInputs(t *testing.T) {
	manager := testPasswordManager(t)
	for _, password := range []string{"short", strings.Repeat("x", maxPasswordBytes+1)} {
		if _, err := manager.Hash(context.Background(), password); err == nil {
			t.Fatalf("Hash(%d bytes) succeeded", len(password))
		}
	}
	for _, params := range []PasswordParams{
		{MemoryKiB: maxMemoryKiB + 1, Iterations: 1, Threads: 1},
		{MemoryKiB: 8, Iterations: maxIterations + 1, Threads: 1},
		{MemoryKiB: 8, Iterations: 1, Threads: 0},
	} {
		if _, err := NewPasswordManager(params, 1); err == nil {
			t.Fatalf("NewPasswordManager(%+v) succeeded", params)
		}
	}
	for _, concurrency := range []int{0, 3} {
		if _, err := NewPasswordManager(PasswordParams{MemoryKiB: 8, Iterations: 1, Threads: 1}, concurrency); err == nil {
			t.Fatalf("NewPasswordManager accepted concurrency %d", concurrency)
		}
	}
}

func TestPasswordVerifyRejectsMalformedOrUnboundedHashes(t *testing.T) {
	manager := testPasswordManager(t)
	for _, encoded := range []string{
		"",
		"$argon2id$v=19$m=4294967295,t=1,p=1$YWJjZGVmZ2hpamtsbW5vcA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2id$v=19$m=8192,m=8192,t=1,p=1$YWJjZGVmZ2hpamtsbW5vcA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"$argon2i$v=19$m=8192,t=1,p=1$YWJjZGVmZ2hpamtsbW5vcA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		if _, err := manager.Verify(context.Background(), encoded, "correct horse battery staple"); err == nil {
			t.Fatalf("Verify() accepted malformed hash %q", encoded)
		}
	}
}

func TestPasswordHashHonorsCanceledContextBeforeWork(t *testing.T) {
	manager := testPasswordManager(t)
	manager.slots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := manager.Hash(ctx, "correct horse battery staple"); err == nil {
		t.Fatal("Hash() ignored canceled context while waiting for capacity")
	}
}

func BenchmarkPasswordHash(b *testing.B) {
	manager, err := NewDefaultPasswordManager(1)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := manager.Hash(context.Background(), "correct horse battery staple"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPasswordVerify(b *testing.B) {
	manager, err := NewDefaultPasswordManager(1)
	if err != nil {
		b.Fatal(err)
	}
	encoded, err := manager.Hash(context.Background(), "correct horse battery staple")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		valid, err := manager.Verify(context.Background(), encoded, "correct horse battery staple")
		if err != nil || !valid {
			b.Fatalf("Verify() = %v, %v", valid, err)
		}
	}
}
