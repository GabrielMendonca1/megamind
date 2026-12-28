package testclock

import (
	"os"
	"runtime"
	"testing"
	"time"
)

func TestClock(t *testing.T) {
	done := make(chan bool, 1)
	go func() {
		time.Sleep(time.Millisecond) // want `a pause is not a wait`
		done <- true
	}()
	time.Sleep(100 * time.Millisecond) // want `a pause is not a wait`
	// lint:testclock nothing may happen meanwhile
	time.Sleep(time.Millisecond)
	for len(done) == 0 {
		time.Sleep(time.Millisecond)
	}
	for range 3 {
		time.Sleep(time.Millisecond)
	}

	start := time.Now()
	<-done
	if time.Since(start) > time.Second { // want `how long it took says how busy the machine is`
		t.Fatal("slow")
	}
	for time.Since(start) < time.Minute {
		if time.Since(start) > time.Second {
			break
		}
	}
	t.Log(time.Since(start))
}

func TestSettings(t *testing.T) {
	os.Setenv("A", "1") // want `use t.Setenv`
	t.Setenv("A", "1")
}

func TestModeEverywhere(t *testing.T) {
	info, err := os.Stat("x")
	if err != nil || info.Mode().Perm() != 0o600 { // want `Windows has no permission bits`
		t.Fatal(err)
	}
}

func TestModeOnUnix(t *testing.T) {
	info, err := os.Stat("x")
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatal(err)
	}
}

func TestTook(t *testing.T) {
	start := time.Now()
	took := time.Since(start)
	if took > 2*time.Second { // want `how long it took says how busy the machine is`
		t.Fatal("slow")
	}
	t.Log(took)
}

type server struct {
	AccessTTL int
	CodeTTL   time.Duration
}

func TestShortLives(t *testing.T) {
	var s server
	s.AccessTTL = 1 // want `AccessTTL is over before the test uses it`
	s.CodeTTL = time.Second // want `CodeTTL is over before the test uses it`
	s.AccessTTL = 25
	s.CodeTTL = time.Minute
	s.CodeTTL = 0 // already over
}

func TestLateEvents(t *testing.T) {
	end := time.Now()
	for range make(chan int) {
		if time.Since(end) > time.Second { // want `how long it took says how busy the machine is`
			t.Fatal("an event after the end")
		}
	}
}
