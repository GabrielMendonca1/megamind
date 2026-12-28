package other

var Hook func()

func SetHook(f func()) { Hook = f }
