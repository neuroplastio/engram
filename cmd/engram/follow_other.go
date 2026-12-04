//go:build !unix

package main

import (
	"context"
	"errors"
)

func followCmd(context.Context, []string) error {
	return errors.New("follow needs a Unix system")
}
