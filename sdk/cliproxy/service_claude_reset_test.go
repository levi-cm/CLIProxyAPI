package cliproxy

import (
	"errors"
	"fmt"
	"testing"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A usage read refused for the token reaches the controller as a token
// rejection, keeping the client's error; any other failure stays plain.
func TestClaudeResetReadErrMarksRejectedToken(t *testing.T) {
	rejected := fmt.Errorf("%w: fetch Claude OAuth usage failed with status 401", claudeauth.ErrResetTokenRejected)
	err := claudeResetReadErr(rejected)
	if !errors.Is(err, coreauth.ErrClaudeResetTokenRejected) || !errors.Is(err, claudeauth.ErrResetTokenRejected) {
		t.Fatalf("err = %v, want both sentinels in the chain", err)
	}
	plain := errors.New("fetch Claude OAuth usage failed with status 429")
	if err := claudeResetReadErr(plain); errors.Is(err, coreauth.ErrClaudeResetTokenRejected) || err != plain {
		t.Fatalf("err = %v, want the plain error unchanged", err)
	}
}
