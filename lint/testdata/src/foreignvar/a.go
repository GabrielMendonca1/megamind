package main

import "foreignvar/other"

type s struct{ Hook func() }

func main() {
	other.Hook = func() {}
	start()
}

func start() {
	other.Hook = nil // want `other.Hook is set while others may read it`
	other.SetHook(nil)
	var x s
	x.Hook = nil
	// lint:foreignvar nothing has started yet
	other.Hook = nil
}
