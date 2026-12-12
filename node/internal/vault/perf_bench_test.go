package vault

import (
	"path/filepath"
	"testing"
	"time"
)

type slowVault struct {
	delay time.Duration
	data  map[string]string
}

func (s *slowVault) Name() string { return "slow-os-store" }
func (s *slowVault) Get(key string) (string, error) {
	time.Sleep(s.delay)
	v, ok := s.data[key]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}
func (s *slowVault) Set(key, value string) error {
	time.Sleep(s.delay)
	s.data[key] = value
	return nil
}
func (s *slowVault) Delete(key string) error {
	time.Sleep(s.delay)
	delete(s.data, key)
	return nil
}

func BenchmarkFileVaultGet(b *testing.B) {
	v := NewFile(filepath.Join(b.TempDir(), "vault.json"))
	if err := v.Set("device.acc_1.arca", "bearer-secret-token"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := v.Get("device.acc_1.arca"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCachedVaultGet(b *testing.B) {
	v := NewCached(NewFile(filepath.Join(b.TempDir(), "vault.json")))
	if err := v.Set("device.acc_1.arca", "bearer-secret-token"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := v.Get("device.acc_1.arca"); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCachedVaultBehavior(t *testing.T) {
	inner := &slowVault{delay: 20 * time.Millisecond, data: map[string]string{}}
	v := NewCached(inner)
	exercise(t, v)

	if err := v.Set("device.acc_1.arca", "tok-1"); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := 0; i < 100; i++ {
		got, err := v.Get("device.acc_1.arca")
		if err != nil || got != "tok-1" {
			t.Fatalf("got %q %v", got, err)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Millisecond {
		t.Fatalf("100 cached vault reads took %v (expected <5ms vs 2000ms uncached)", elapsed)
	}
}
