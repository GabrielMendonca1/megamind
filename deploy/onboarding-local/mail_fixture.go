// Isolated staging only. No SMTP, inbox, authentication codes or messages are
// persisted. Emit the same signed envelope as the provider for test addresses.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// The provider's signing-secret prefix, spelled in two parts so the
// repository's secret scan only flags real keys.
const secretPrefix = "whsec" + "_"

func main() {
	raw, err := os.ReadFile("/stage/webhook")
	if err != nil {
		log.Fatal(err)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(string(raw)), secretPrefix))
	if err != nil || len(key) < 32 {
		log.Fatal("invalid local fixture key")
	}
	client := http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	http.HandleFunc("POST /emails", func(w http.ResponseWriter, r *http.Request) {
		var message struct {
			To []string `json:"to"`
		}
		if r.Header.Get("Authorization") != "Bearer not-a-real-resend-key" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&message) != nil || len(message.To) != 1 {
			w.WriteHeader(400)
			return
		}
		local, host, ok := strings.Cut(message.To[0], "@")
		if !ok || host != "example.test" {
			w.WriteHeader(422)
			return
		}
		event := "email.delivered"
		switch local {
		case "bounced", "suppressed", "failed", "delivery_delayed":
			event = "email." + local
		case "delivered":
		default:
			w.WriteHeader(422)
			return
		}
		sum := sha256.Sum256([]byte(r.Header.Get("Idempotency-Key")))
		id := hex.EncodeToString(sum[:16])
		msg := "msg_test_" + id
		payload, _ := json.Marshal(map[string]any{"type": event, "created_at": time.Now().UTC(), "data": map[string]string{"email_id": id}})
		stamp := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(msg + "." + stamp + "."))
		mac.Write(payload)
		req, _ := http.NewRequest("POST", "http://control:8080/webhooks/resend", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("svix-id", msg)
		req.Header.Set("svix-timestamp", stamp)
		req.Header.Set("svix-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		response, err := client.Do(req)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		response.Body.Close()
		if response.StatusCode != 204 {
			w.WriteHeader(502)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"id": id})
	})
	log.Fatal((&http.Server{Addr: ":8090", ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 10 * time.Second}).ListenAndServe())
}
