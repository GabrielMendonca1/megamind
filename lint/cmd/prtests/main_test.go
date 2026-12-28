package main

import (
	"reflect"
	"testing"
)

func source(folder, body string) tests {
	out := tests{}
	add(out, folder, "package x\n"+body)
	return out
}

func TestCompare(t *testing.T) {
	before := source("server/a", "func TestKept(t *T) {\n\tone()\n}\nfunc TestChanged(t *T) { one() }\nfunc TestGone(t *T) {}\nfunc TestMoved(t *T) { two() }\nfunc helper() {}")
	after := source("server/a", "func TestKept(t *T) {\n\tone()\n}\nfunc TestChanged(t *T) { two() }\nfunc TestNew(t *T) {}")
	add(after, "server/b", "package y\nfunc TestMoved(t *T) { two() }")
	gone, changed := compare(before, after)
	if want := []string{"TestGone"}; !reflect.DeepEqual(gone, want) {
		t.Errorf("gone %v, want %v", gone, want)
	}
	if want := []string{"TestChanged", "TestNew"}; !reflect.DeepEqual(changed["server/a"], want) || len(changed["server/b"]) != 0 {
		t.Errorf("changed %v, want %v", changed, want)
	}
}

func TestDeclared(t *testing.T) {
	said := declared("Fix it\n\nRemoves-test: TestA the tool is gone\nRemoves-test: TestNoReason\nTestC went too\n")
	if !reflect.DeepEqual(said, map[string]bool{"TestA": true}) {
		t.Errorf("declared %v", said)
	}
}

func TestRounds(t *testing.T) {
	ran := map[string]int{}
	turns := 0
	run := func(folder string, turn int) bool {
		turns++
		if folder != "bad" && turn != ran[folder] {
			t.Errorf("%s: turn %d after %d", folder, turn, ran[folder])
		}
		ran[folder]++
		return folder != "bad"
	}
	done, failed := rounds([]string{"a", "bad", "c"}, func() bool { return true }, run)
	if done != inAll || ran["a"] != inAll || ran["c"] != inAll || ran["bad"] != 1 || len(failed) != 1 {
		t.Fatal(done, failed, ran)
	}
	// Out of time from the start: everything still runs once.
	clear(ran)
	if done, _ := rounds([]string{"a", "b"}, func() bool { return false }, run); done != 1 || ran["a"] != 1 || ran["b"] != 1 {
		t.Fatal(done, ran)
	}
	// Out of time in the middle of a round: it does not count.
	clear(ran)
	turns = 0
	if done, _ := rounds([]string{"a", "b"}, func() bool { return turns < 5 }, run); done != 2 || ran["a"] != 3 || ran["b"] != 2 {
		t.Fatal(done, ran)
	}
}
