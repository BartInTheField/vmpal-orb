package vmpal

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"
)

// script answers each command with fixed output and exit code, recording the arguments.
func script(out string, code int, got *[]string) ExecFunc {
	return func(_ context.Context, args []string, w io.Writer) (int, error) {
		*got = args
		io.WriteString(w, out)
		return code, nil
	}
}

func TestInfo(t *testing.T) {
	var args []string
	c := NewWithExec(script(`{"id":"0E60","name":"t","state":"stopped","settings":{"sharedFolders":[{"name":"Downloads","path":"/Users/me/Downloads"}]}}`, 0, &args), nil)
	info, err := c.Info(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if info.State != "stopped" || len(info.Settings.SharedFolders) != 1 || info.Settings.SharedFolders[0].Path != "/Users/me/Downloads" {
		t.Fatalf("info = %+v", info)
	}
	if !slices.Equal(args, []string{"info", "t", "--json"}) {
		t.Fatalf("args = %q", args)
	}
}

func TestInfoMissingVM(t *testing.T) {
	var args []string
	c := NewWithExec(script("vmpal: VMPal has no VM “x”. vmpal list lists them.\n", 1, &args), nil)
	info, err := c.Info(context.Background(), "x")
	if info != nil || err != nil {
		t.Fatalf("info, err = %v, %v; want nil, nil", info, err)
	}
	ok, err := c.Exists(context.Background(), "x")
	if ok || err != nil {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
}

func TestInfoOtherFailure(t *testing.T) {
	var args []string
	c := NewWithExec(script("vmpal: VMPal isn't responding\n", 1, &args), nil)
	if _, err := c.Info(context.Background(), "x"); err == nil {
		t.Fatal("want an error")
	}
}

func TestExecArgs(t *testing.T) {
	var args []string
	c := NewWithExec(script("", 0, &args), nil)
	err := c.Exec(context.Background(), "vm", ExecOptions{Admin: true, Env: []string{"ORB_TOKEN"}, Timeout: 30 * time.Second}, "/bin/sh", "-c", "true")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"exec", "vm", "--admin", "--env", "ORB_TOKEN", "--timeout", "30s", "--", "/bin/sh", "-c", "true"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
}

func TestExitErrorMessage(t *testing.T) {
	var args []string
	c := NewWithExec(script("working…\nvmpal: “t” is running: shut it down first.\n", 1, &args), nil)
	err := c.Clone(context.Background(), "t", "u")
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("err = %v", err)
	}
	if want := "vmpal clone t --name u: exit 1: vmpal: “t” is running: shut it down first."; err.Error() != want {
		t.Fatalf("Error() = %q, want %q", err.Error(), want)
	}

	c = NewWithExec(script("vmpal: --timeout is for --start.\n  clone <VM> [--name <name>]\n", 2, &args), nil)
	err = c.Clone(context.Background(), "t", "u")
	if want := "vmpal clone t --name u: exit 2: vmpal: --timeout is for --start."; err == nil || err.Error() != want {
		t.Fatalf("Error() = %v, want %q", err, want)
	}
}

func TestDur(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "1s", 1500 * time.Millisecond: "2s", 2 * time.Minute: "120s"} {
		if got := dur(d); got != want {
			t.Errorf("dur(%v) = %q, want %q", d, got, want)
		}
	}
}
