package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/koltsovdev/pandbox/internal/workspaceinit"
)

func main() {
	var request workspaceinit.Request
	flag.StringVar(&request.Workspace, "workspace", "/workspace", "workspace root")
	flag.StringVar(&request.OperationID, "operation", "", "durable operation ID")
	flag.StringVar(&request.SpecFingerprint, "fingerprint", "", "resolved specification fingerprint")
	flag.StringVar(&request.CloneURL, "url", "", "HTTPS repository URL")
	flag.StringVar(&request.Branch, "branch", "", "branch to checkout")
	flag.Parse()
	if err := workspaceinit.Run(context.Background(), request); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(workspaceinit.ExitCode(err))
	}
}
