package jiami

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"math/big"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pkg/errors"

	"github.com/fumin/jiami/api"
	"github.com/fumin/jiami/config/backendconfig"
	"github.com/fumin/jiami/util"
	"github.com/fumin/jiami/util/monero"
)

func TestVMTopup(t *testing.T) {
	t.Parallel()
	b := newBackend(t, insertVM)
	t.Cleanup(b.Close)

	// Send money.
	const usageLimit time.Duration = time.Hour
	amount := monero.Piconero(usageLimit.Hours() * api.VMPriceXMRPicoPerHour)
	txid0 := transfer(b.s.C.XMR, backendconfig.Default.TestXMR1, amount)

	// Top up.
	topupIn0 := api.VMTopupIn{Method: api.MethodXMR, PaymentTx: txid0}
	topupOut0, err := b.c.VMTopup(topupIn0)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if !topupOut0.Running {
		t.Errorf("%+v", topupOut0)
	}
	id := topupOut0.ID
	// The same payment cannot be redeemed again, whatever its spelling.
	for _, in := range []api.VMTopupIn{
		{Method: api.MethodXMR, PaymentTx: txid0, ID: id},
		{Method: "xmr1", PaymentTx: txid0, ID: id},
		{Method: api.MethodXMR, PaymentTx: strings.ToUpper(txid0), ID: id},
	} {
		if out, err := b.c.VMTopup(in); err == nil {
			t.Errorf("replay %+v succeeded %+v", in, out)
		}
	}
	vm0, err := b.c.VMInfo(api.VMInfoIn{ID: id})
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if !(vm0.UsageLimit == int(usageLimit.Seconds()) && vm0.Usage == 0 && vm0.Running) {
		t.Errorf("%+v", vm0)
	}

	// Use VM.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Sleep a while to record usage.
	if _, _, err := vmRun(ctx, b.hs.URL, id, "sleep 0.2\nexit\n"); err != nil {
		t.Fatalf("%+v", err)
	}
	stdout, status, err := vmRun(ctx, b.hs.URL, id, "echo hello\nexit\n")
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if status["status"] != "Success" {
		t.Fatalf("%s %q", mustJSON(t, status), stdout)
	}
	if !hasLine(stdout, "hello") {
		t.Fatalf("%q", stdout)
	}

	// Top up for the same VM.
	txid1 := transfer(b.s.C.XMR, backendconfig.Default.TestXMR1, amount)
	topupIn1 := api.VMTopupIn{Method: api.MethodXMR, PaymentTx: txid1, ID: id}
	if _, err := b.c.VMTopup(topupIn1); err != nil {
		t.Fatalf("%+v", err)
	}
	vm1, err := b.c.VMInfo(api.VMInfoIn{ID: id})
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if !(vm1.UsageLimit == int(2*usageLimit.Seconds()) && vm1.Usage > vm0.Usage) {
		t.Errorf("%+v", vm1)
	}
}

func TestVMTopupETH(t *testing.T) {
	t.Parallel()
	b := newBackend(t, nil)
	t.Cleanup(b.Close)

	// Send money.
	const usageLimit time.Duration = time.Hour
	amount := big.NewInt(int64(usageLimit.Hours() * api.VMPriceETHWeiPerHour))
	txid0 := ethTransfer(b.s.C.ETHAddr, b.ethDevAcc, amount)
	sig0 := ethSign(b.ethDevAcc, txid0.Bytes())

	// Top up.
	topupIn0 := api.VMTopupIn{Method: api.MethodETH, PaymentTx: txid0.Hex(), Signature: sig0}
	topupOut0, err := b.c.VMTopup(topupIn0)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if !(topupOut0.UsageLimit == int(usageLimit.Seconds()) && topupOut0.Running) {
		t.Errorf("%+v", topupOut0)
	}
	id := topupOut0.ID

	// Top up for the same VM.
	txid1 := ethTransfer(b.s.C.ETHAddr, b.ethDevAcc, amount)
	sig1 := ethSign(b.ethDevAcc, txid1.Bytes())
	topupIn1 := api.VMTopupIn{Method: api.MethodETH, PaymentTx: txid1.Hex(), Signature: sig1, ID: id}
	vm1, err := b.c.VMTopup(topupIn1)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	if !(vm1.ID == id && vm1.UsageLimit == int(2*usageLimit.Seconds())) {
		t.Errorf("%+v", vm1)
	}
}

func TestVMLogin(t *testing.T) {
	t.Parallel()
	b := newBackend(t, insertVM)
	t.Cleanup(b.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	vms, err := runnableVMs(ctx, b.s.DB)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	conn, _, err := websocket.Dial(ctx, b.hs.URL+"/VMLogin", vmDialOptions(vms[0].ID))
	if err != nil {
		t.Fatalf("%+v", err)
	}
	defer conn.CloseNow()
	send := func(ch byte, data string) {
		if err := conn.Write(ctx, websocket.MessageBinary, append([]byte{ch}, data...)); err != nil {
			t.Fatalf("%+v", err)
		}
	}

	var stdout bytes.Buffer
	var status map[string]any
	// read reads a message, appending stdout, and parsing the status.
	read := func() {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("%+v %q", err, stdout.String())
		}
		switch msg[0] {
		case v5Stdout:
			stdout.Write(msg[1:])
		case v5Error:
			if err := json.Unmarshal(msg[1:], &status); err != nil {
				t.Fatalf("%+v", err)
			}
		default:
			t.Fatalf("unexpected channel %d %q", msg[0], msg)
		}
	}
	readUntil := func(want string) {
		for !strings.Contains(stdout.String(), want) {
			if status != nil {
				t.Fatalf("%q does not contain %q", stdout.String(), want)
			}
			read()
		}
	}

	send(v5Resize, `{"Width":123,"Height":45}`)
	send(v5Stdin, "echo user=$(id -un) size=$(stty size) pwd=$PWD\n")
	readUntil("user=ubuntu size=45 123 pwd=/home/ubuntu")

	// Resizing while a command runs sends it SIGWINCH.
	send(v5Stdin, `sh -c 'trap "echo winch=\$(stty size); exit" WINCH; echo ready; while :; do sleep 0.1; done'`+"\n")
	readUntil("ready\r\n")
	send(v5Resize, `{"Width":67,"Height":8}`)
	readUntil("winch=8 67")

	// Ctrl-C interrupts the running command, but not the session.
	send(v5Stdin, `sh -c 'trap "echo interrupted; exit" INT; echo started; while :; do sleep 0.1; done'`+"\n")
	readUntil("started\r\n")
	send(v5Stdin, "\x03")
	readUntil("interrupted\r\n")

	send(v5Stdin, "exit 3\n")
	for status == nil {
		read()
	}
	if status["reason"] != "NonZeroExitCode" || !strings.Contains(string(mustJSON(t, status)), `"message":"3"`) {
		t.Fatalf("%s", mustJSON(t, status))
	}
	if _, _, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("%+v", err)
	}
}

func TestRestartCrashedVM(t *testing.T) {
	t.Parallel()
	id := util.RandStr()
	b := newBackend(t, func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, "INSERT INTO vm (id, usageLimit, usage, createAt) VALUES (?, ?, ?, ?)", id, int(time.Hour.Seconds()), 0, time.Now().Unix())
		return errors.Wrap(err, "")
	})
	t.Cleanup(b.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The VM is started by NewServer.
	old := b.s.vms.Get(id)
	if old <= 0 {
		t.Fatalf("vm not started: %d", old)
	}

	// Crash the VM, so that it exits with a non-zero status.
	if err := syscall.Kill(old, syscall.SIGKILL); err != nil {
		t.Fatalf("%+v", err)
	}

	// Check that a new VM is started.
	for {
		if pid := b.s.vms.Get(id); pid > 0 && pid != old {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("vm not restarted")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func TestStartRunscFailure(t *testing.T) {
	t.Parallel()
	b := newBackend(t, nil)
	t.Cleanup(b.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// Create sandbox config that fails before the poststart hook.
	cfg := b.s.vms.cfg
	cfg.Root = filepath.Join(t.TempDir(), "nonexistent")

	// Check startRunsc fails immediately.
	start := time.Now()
	cmd, err := startRunsc(ctx, ctx, filepath.Join(t.TempDir(), "vm"), cfg)
	if err == nil {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("expected error")
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("took %v, want prompt return: %+v", took, err)
	}
}

func TestMoveOldVMs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := openDB(ctx, "file:/"+t.Name()+"?vfs=memdb")
	if err != nil {
		t.Fatalf("%+v", err)
	}
	defer db.Close()

	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour).Unix()
	recent := now.Add(-6 * 24 * time.Hour).Unix()
	vms := []struct {
		id         string
		usageLimit int
		usage      int
		createAt   int64
	}{
		{"oldEnded", 10, 11, old},
		{"oldExact", 10, 10, old},
		{"oldEndedRecently", 10, 7 * 24 * 3600, old}, // created long ago, but ran until a day ago
		{"oldRunning", 10, 5, old},
		{"recentEnded", 10, 11, recent},
	}
	for _, m := range vms {
		if _, err := db.ExecContext(ctx, "INSERT INTO vm (id, usageLimit, usage, createAt) VALUES (?, ?, ?, ?)", m.id, m.usageLimit, m.usage, m.createAt); err != nil {
			t.Fatalf("%+v", err)
		}
	}

	ids := func(table string) []string {
		rows, err := db.QueryContext(ctx, "SELECT id FROM "+table+" ORDER BY id")
		if err != nil {
			t.Fatalf("%+v", err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("%+v", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%+v", err)
		}
		return ids
	}

	// Moving twice is the same as moving once.
	for range 2 {
		if err := moveOldVMs(ctx, db); err != nil {
			t.Fatalf("%+v", err)
		}
		if got, want := ids("vm"), []string{"oldEndedRecently", "oldRunning", "recentEnded"}; !slices.Equal(got, want) {
			t.Errorf("vm got %q, want %q", got, want)
		}
		if got, want := ids("old_vm"), []string{"oldEnded", "oldExact"}; !slices.Equal(got, want) {
			t.Errorf("old_vm got %q, want %q", got, want)
		}
	}

	// The moved VM keeps its values.
	var usageLimit, usage int
	var createAt int64
	if err := db.QueryRowContext(ctx, "SELECT usageLimit, usage, createAt FROM old_vm WHERE id=?", "oldEnded").Scan(&usageLimit, &usage, &createAt); err != nil {
		t.Fatalf("%+v", err)
	}
	if usageLimit != 10 || usage != 11 || createAt != old {
		t.Errorf("got %d %d %d", usageLimit, usage, createAt)
	}
}

func insertVM(ctx context.Context, db *sql.DB) error {
	usageLimit := time.Hour
	if _, err := db.ExecContext(ctx, "INSERT INTO vm (id, usageLimit, usage, createAt) VALUES (?, ?, ?, ?)", util.RandStr(), int(usageLimit.Seconds()), 0, time.Now().Unix()); err != nil {
		return errors.Wrap(err, "")
	}
	return nil
}

func mustJSON(t *testing.T, v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	return b
}

// vmRun logs in to the VM id, types input into its shell, and returns the shell's output and exit status.
func vmRun(ctx context.Context, baseURL, id, input string) (string, map[string]any, error) {
	// Log in with the cookie, as a browser does.
	// The server only accepts the cookie from the same origin.
	opts := &websocket.DialOptions{
		Subprotocols: []string{"v5.channel.k8s.io"},
		HTTPHeader: http.Header{
			"Origin": []string{baseURL},
			"Cookie": []string{(&http.Cookie{Name: cookieNameVMID, Value: id}).String()},
		},
	}
	conn, _, err := websocket.Dial(ctx, baseURL+"/VMLogin", opts)
	if err != nil {
		return "", nil, errors.Wrap(err, "")
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageBinary, append([]byte{v5Stdin}, input...)); err != nil {
		return "", nil, errors.Wrap(err, "")
	}

	var stdout bytes.Buffer
	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			return stdout.String(), nil, errors.Wrapf(err, "%q", stdout.String())
		}
		switch msg[0] {
		case v5Stdout:
			stdout.Write(msg[1:])
		case v5Error:
			var status map[string]any
			if err := json.Unmarshal(msg[1:], &status); err != nil {
				return stdout.String(), nil, errors.Wrap(err, "")
			}
			return stdout.String(), status, nil
		default:
			return stdout.String(), nil, errors.Errorf("unexpected channel %d %q", msg[0], msg)
		}
	}
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

// hasLine reports whether the terminal output contains want as a whole line.
// This excludes the terminal echoing the command that printed want, such as "$ echo want".
func hasLine(output, want string) bool {
	output = ansiEscape.ReplaceAllString(output, "")
	return slices.Contains(strings.FieldsFunc(output, func(r rune) bool { return r == '\r' || r == '\n' }), want)
}

// vmDialOptions returns the options for dialing /VMLogin, which takes the VM ID as a Bearer token.
func vmDialOptions(id string) *websocket.DialOptions {
	return &websocket.DialOptions{
		Subprotocols: []string{"v5.channel.k8s.io"},
		HTTPHeader:   http.Header{"Authorization": []string{"Bearer " + id}},
	}
}
