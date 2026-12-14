package access

import (
	"context"
	"testing"
	"time"

	"github.com/lutrarutra/codeflower-gardener/internal/config"
	"github.com/lutrarutra/codeflower-gardener/internal/github"
)

type roles map[string]string

func (r roles) Permission(_ context.Context, login string) (string, error) { return r[login], nil }
func (roles) Comments(context.Context, int) ([]github.Comment, error)      { return nil, nil }
func (roles) RecentComments(context.Context, time.Time) ([]github.Comment, error) {
	return nil, nil
}

// TestCheckIsSafeWithoutAPermission: rules that name no permission, or one
// access does not know, must not let everyone through.
func TestCheckIsSafeWithoutAPermission(t *testing.T) {
	api := roles{"outsider": "none", "reader": "read", "writer": "write", "maintainer": "maintain", "owner": "admin"}
	for permission, allowed := range map[string][]string{
		"":         {"writer", "maintainer", "owner"},
		"bogus":    {"owner"},
		"maintain": {"maintainer", "owner"},
	} {
		for login := range api {
			decision, err := Check(context.Background(), api, github.User{Login: login, Type: "User"}, config.Access{Permission: permission}, "runs")
			want := false
			for _, a := range allowed {
				want = want || a == login
			}
			if err != nil || decision.Allowed != want {
				t.Errorf("permission %q, @%s: %+v, %v; want allowed %v", permission, login, decision, err, want)
			}
		}
	}
}
