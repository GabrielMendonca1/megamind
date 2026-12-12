package megamind

import (
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

func directoryRequestUser(e *core.RequestEvent) *omniFailure {
	if e.Auth == nil || e.Auth.Collection().Name != "users" {
		return nil
	}
	return directoryCheckUser(e.App, e.Auth.Id)
}

// Apply membership in addition to, not instead of, the native collection rules.
func directoryBindPocketBase(app core.App) {
	app.OnRecordsListRequest().BindFunc(func(e *core.RecordsListRequestEvent) error {
		if f := directoryRequestUser(e.RequestEvent); f != nil {
			return omniWriteError(e.RequestEvent, f)
		}
		return e.Next()
	})
	app.OnRecordViewRequest().BindFunc(func(e *core.RecordRequestEvent) error {
		if f := directoryRequestUser(e.RequestEvent); f != nil {
			return omniWriteError(e.RequestEvent, f)
		}
		return e.Next()
	})
	write := func(e *core.RecordRequestEvent) error {
		if e.Auth == nil || e.Auth.Collection().Name != "users" || !directoryGateEnabled(e.App) {
			return e.Next()
		}
		return e.App.RunInTransaction(func(tx core.App) error {
			if f := directoryCheckRawWrite(e.RequestEvent, tx); f != nil {
				return omniWriteError(e.RequestEvent, f)
			}
			previous := e.App
			e.App = tx
			defer func() { e.App = previous }()
			return e.Next()
		})
	}
	app.OnRecordCreateRequest().BindFunc(write)
	app.OnRecordUpdateRequest().BindFunc(write)
	app.OnRecordDeleteRequest().BindFunc(write)
	app.OnRecordAuthRequest("users").BindFunc(func(e *core.RecordAuthRequestEvent) error {
		if f := directoryCheckUser(e.App, e.Record.Id); f != nil {
			return omniWriteError(e.RequestEvent, f)
		}
		return e.Next()
	})
	app.OnFileTokenRequest().BindFunc(func(e *core.FileTokenRequestEvent) error {
		if f := directoryRequestUser(e.RequestEvent); f != nil {
			return omniWriteError(e.RequestEvent, f)
		}
		return e.Next()
	})
	app.OnFileDownloadRequest().BindFunc(func(e *core.FileDownloadRequestEvent) error {
		if f := directoryRequestUser(e.RequestEvent); f != nil {
			return omniWriteError(e.RequestEvent, f)
		}
		if token := e.Request.URL.Query().Get("token"); token != "" && directoryGateEnabled(e.App) {
			auth, err := e.App.FindAuthRecordByToken(token, core.TokenTypeFile)
			if err == nil && auth.Collection().Name == "users" {
				if f := directoryCheckUser(e.App, auth.Id); f != nil {
					return omniWriteError(e.RequestEvent, f)
				}
			}
		}
		return e.Next()
	})
	app.OnRealtimeConnectRequest().BindFunc(func(e *core.RealtimeConnectRequestEvent) error {
		// PocketBase registers the stream before invoking this hook; check again
		// after the router guard to cover a simultaneous deregistration.
		if disabled, err := directoryDisabled(e.App); err != nil || disabled {
			e.Client.Discard()
			return directoryError(410, "hub_deregistered", "This hub is no longer in service.").write(e.RequestEvent)
		}
		return e.Next()
	})
	app.OnRealtimeSubscribeRequest().BindFunc(func(e *core.RealtimeSubscribeRequestEvent) error {
		if f := directoryRequestUser(e.RequestEvent); f != nil {
			return omniWriteError(e.RequestEvent, f)
		}
		return e.Next()
	})
	app.OnRealtimeMessageSend().BindFunc(func(e *core.RealtimeMessageEvent) error {
		auth, _ := e.Client.Get(apis.RealtimeClientAuthKey).(*core.Record)
		if auth != nil && auth.Collection().Name == "users" && directoryCheckUser(e.App, auth.Id) != nil {
			return nil
		}
		return e.Next()
	})
}

func directoryCloseRealtime(app core.App, user string) {
	for _, client := range app.SubscriptionsBroker().Clients() {
		auth, _ := client.Get(apis.RealtimeClientAuthKey).(*core.Record)
		if auth != nil && auth.Collection().Name == "users" && auth.Id == user {
			client.Discard()
		}
	}
}

// Run a work operation on the same writer as directory removal. The fresh
// device check also catches a removal followed immediately by a rejoin.
func directoryDeviceWork(s omniScope, work func(omniScope) (any, *omniFailure)) (any, *omniFailure) {
	if !directoryGateEnabled(s.app) && !directoryAccountLogin() {
		return work(s)
	}
	var result any
	err := s.app.RunInTransaction(func(tx core.App) error {
		if f := directoryCheckUser(tx, s.user.Id); f != nil {
			return f
		}
		if !directoryDeviceCurrent(tx, s.device) {
			return omniFail("unauthenticated")
		}
		s.app = tx
		var f *omniFailure
		result, f = work(s)
		if f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return result, nil
}

func directoryDeviceCurrent(tx core.App, device *core.Record) bool {
	if device == nil {
		return false
	}
	fresh, err := tx.FindRecordById("mm_devices", device.Id)
	return err == nil && omniDeviceStatus(fresh) == "active" && fresh.GetString("owner") == device.GetString("owner") && fresh.GetString("credential_hash") == device.GetString("credential_hash")
}

func directoryCheckBrowserWrite(e *core.RequestEvent, tx core.App, user *core.Record) *omniFailure {
	if !directoryGateEnabled(tx) && !directoryAccountLogin() {
		return nil
	}
	fresh, err := tx.FindAuthRecordByToken(omniBearer(e), core.TokenTypeAuth)
	if err != nil || fresh.Collection().Name != "users" || fresh.Id != user.Id {
		return omniFail("unauthenticated")
	}
	return directoryCheckUser(tx, user.Id)
}

// Refuse raw authenticated writes authorized by a token that changed after
// PocketBase loaded the request's Auth record.
func directoryCheckRawWrite(e *core.RequestEvent, tx core.App) *omniFailure {
	if f := directoryCheckUser(tx, e.Auth.Id); f != nil {
		return f
	}
	fresh, err := tx.FindRecordById("users", e.Auth.Id)
	if err != nil || fresh.GetString("tokenKey") != e.Auth.GetString("tokenKey") {
		return omniFail("unauthenticated")
	}
	return nil
}

// Recheck the authorization of a device inside an existing transaction.
func directoryCheckDeviceWrite(tx core.App, user, device *core.Record) *omniFailure {
	if !directoryGateEnabled(tx) && !directoryAccountLogin() {
		return nil
	}
	if f := directoryCheckUser(tx, user.Id); f != nil {
		return f
	}
	if !directoryDeviceCurrent(tx, device) {
		return omniFail("unauthenticated")
	}
	return nil
}

// Enforced membership is also checked on the non-collection legacy hub routes.
func CheckDirectoryRequest(e *core.RequestEvent) error {
	if f := directoryRequestUser(e); f != nil {
		return omniWriteError(e, f)
	}
	return e.Next()
}
