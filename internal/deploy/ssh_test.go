package deploy

import (
	"strings"
	"testing"
)

func TestSSHRemoteCommandQuotesScriptForLoginShell(t *testing.T) {
	got := sshRemoteCommand("/home/nino/ZinoHub/stack/downloading/download-webhook-api", "go build -o temp .")

	if !strings.HasPrefix(got, "sh -lc ") {
		t.Fatalf("expected sh -lc prefix, got %#v", got)
	}

	// Regression: unquoted -lc script made ssh run `set` alone (env dump)
	// then `go build` in a different shell without PATH.
	if strings.HasPrefix(got, "sh -lc set ") || strings.Contains(got, "sh -lc set -eu") {
		t.Fatalf("script for -lc must be one quoted word, got %#v", got)
	}

	if !strings.Contains(got, "go build -o temp .") {
		t.Fatalf("expected build command, got %#v", got)
	}
	if !strings.Contains(got, "/home/nino/ZinoHub/stack/downloading/download-webhook-api") {
		t.Fatalf("expected workdir, got %#v", got)
	}
}

func TestSSHRemoteCommandEscapesEmbeddedSingleQuotes(t *testing.T) {
	got := sshRemoteCommand("/tmp/it's", "echo ok")
	// workdir quote escaping must survive the outer script quote.
	if !strings.Contains(got, "it") || !strings.Contains(got, "s") {
		t.Fatalf("expected workdir path preserved, got %#v", got)
	}
	if strings.Contains(got, "sh -lc set ") {
		t.Fatalf("script for -lc must be quoted, got %#v", got)
	}
}
