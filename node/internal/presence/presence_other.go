//go:build !darwin

package presence

import "context"

func Create(context.Context, string) (Key, error) { return Key{}, ErrUnavailable }

func Sign(_ context.Context, _ string, _ Key, _ string, _ []byte) (string, error) {
	return "", ErrUnavailable
}
