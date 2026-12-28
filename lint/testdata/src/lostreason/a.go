package lostreason

import "context"

func f() error { return nil }

func bad() bool {
	ok := f() == nil // want `why this failed is lost`
	_ = ok
	return f() != nil // want `why this failed is lost`
}

func still(ctx context.Context) bool { return ctx.Err() == nil }

func good() error {
	if f() == nil {
		return nil
	}
	err := f()
	stopped := err == nil
	_ = stopped
	return err
}
