package main

import (
	"errors"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

type pausedLoginMail struct {
	started chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (m *pausedLoginMail) Send(_, _, _ string) error {
	first := false
	m.once.Do(func() { close(m.started); first = true })
	if first {
		<-m.resume
	}
	return errors.New("simulated outage")
}

func TestSingleBrowserSendDuringResendFailure(t *testing.T) {
	f := newFixture(t, nil)
	b := &browserTest{}
	status(t, f.page(b, "/login", nil), 200)
	if b.login == nil || !b.login.HttpOnly || !b.login.Secure {
		t.Fatal("login form needs a secure challenge cookie")
	}
	first := b.login.Value
	const email = "synthetic@example.com"
	form := url.Values{"email": {email}}
	status(t, f.page(b, "/login/send", form), 303)
	if first != b.login.Value {
		t.Fatal("challenge changed on submit")
	}
	old := f.mail.code(email)
	m := &pausedLoginMail{started: make(chan struct{}), resume: make(chan struct{})}
	f.s.mail = m
	other := *b
	form.Set("resend", "1")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.page(&other, "/login/send", form) }()
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(m.resume) }) }
	defer release()
	select {
	case <-m.started:
	case <-time.After(3 * time.Second):
		t.Fatal("mail did not start")
	}
	w := f.page(b, "/login/send", form)
	status(t, w, 409)
	pageContains(t, w, "envio em andamento")
	status(t, f.verify(b, email, old), 409)
	release()
	status(t, <-done, 503)
	if count(f.s.readDB, `SELECT count(*) FROM login_limits WHERE email=? AND kind='send'`, email) != 2 {
		t.Fatal("extra delivery attempt")
	}
	status(t, f.verify(b, email, old), 303)
}
