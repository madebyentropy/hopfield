package stream

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func traceRecoveryProbe(err, cause error) {
	file, openErr := os.OpenFile(filepath.Join(os.TempDir(), fmt.Sprintf("tnl-action-expiry-error-types-%d.log", os.Getpid())), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if openErr != nil {
		return
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || info.Size() >= 64<<10 {
		return
	}
	fmt.Fprintf(file, "recovery pid=%d cause=%T\n", os.Getpid(), cause)
	var visit func(error)
	visit = func(err error) {
		fmt.Fprintf(file, "type=%T canceled=%t deadline=%t\n", err, err == context.Canceled, err == context.DeadlineExceeded)
		if err == nil {
			return
		}
		for _, prefix := range []string{"renew connector pair:", "prepare connector renewal openings:", "install connector renewal after authority expired:", "renew connector authority:", "recover connector binding:", "maintain connector leg"} {
			if strings.HasPrefix(err.Error(), prefix) {
				fmt.Fprintln(file, "boundary", prefix)
				break
			}
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range wrapped.Unwrap() {
				visit(child)
			}
		case interface{ Unwrap() error }:
			visit(wrapped.Unwrap())
		}
	}
	visit(err)
}
