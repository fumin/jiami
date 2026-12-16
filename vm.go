package jiami

import (
	"cmp"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	texttemplate "text/template"
	"time"

	"github.com/coder/websocket"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/fumin/jiami/api"
	"github.com/fumin/jiami/auth"
	"github.com/fumin/jiami/config"
	"github.com/fumin/jiami/util"
	"github.com/fumin/jiami/util/gvisor"
	"github.com/fumin/jiami/util/pseudoterminal"
)

const (
	// From the client: terminal input.
	v5Stdin = 0
	// From the server: terminal output.
	// The terminal combines stdout and stderr, so the stderr channel 2 is unused.
	v5Stdout = 1
	// From the server: a JSON Status, sent once after the shell exits.
	v5Error = 3
	// From the client: a JSON terminal size, like {"Width":80,"Height":24}.
	v5Resize = 4
	// A message whose payload is the channel that the sender has closed.
	v5Close = 255
)

//go:embed tmpl/vmdoc/vmdoc.html
var vmDocHTML string
var vmDocTmpl = template.Must(commonTmpl().Parse(vmDocHTML))

//go:embed tmpl/vmdoc/vmdoc.md
var vmDocMD string
var vmDocMDTmpl = texttemplate.Must(texttemplate.New("vmdoc.md").Parse(vmDocMD))

func VMDoc(s *Server, w http.ResponseWriter, r *http.Request) {
	type runningVM struct {
		RemainingStr string
		remaining    time.Duration
	}
	runnables, err := runnableVMs(r.Context(), s.DB)
	if err != nil {
		http.Error(w, fmt.Sprintf("%+v", err), http.StatusInternalServerError)
		return
	}
	vms := make([]runningVM, 0, len(runnables))
	for _, m := range runnables {
		d := time.Duration(m.UsageLimit-m.Usage) * time.Second
		vms = append(vms, runningVM{RemainingStr: formatRemaining(d), remaining: d})
	}
	if len(vms) == 0 {
		now := time.Now()
		deadline := nextMonday(now)
		m := runningVM{remaining: deadline.Sub(now)}
		m.RemainingStr = formatRemaining(m.remaining)
		vms = append(vms, m)
	}
	slices.SortFunc(vms, func(a, b runningVM) int { return cmp.Compare(a.remaining, b.remaining) })

	body, err := renderMarkdown(vmDocMDTmpl, struct{ Scheme, Host, Onion string }{Scheme: getScheme(r.Host), Host: r.Host, Onion: config.Onion})
	if err != nil {
		http.Error(w, fmt.Sprintf("%+v", err), http.StatusInternalServerError)
		return
	}

	page := struct {
		Common      pageCommon
		PathVMSetID string
		VMs         []runningVM
		MaxVMs      int
		Body        template.HTML
	}{
		Common:      getPageCommon(s, r),
		PathVMSetID: PathVMSetID,
		VMs:         vms,
		MaxVMs:      s.C.VMMaxNum,
		Body:        body,
	}
	vmDocTmpl.Execute(w, page)
}

func VMTopup(ctx context.Context, s *Server, in api.VMTopupIn) (out VM, err error) {
	paid, err := vmPaid(ctx, s, in)
	if err != nil {
		return out, errors.Wrap(err, "")
	}

	newVM := false
	id := in.ID
	if id == "" {
		newVM = true
		id = util.RandStr()
	}

	if newVM {
		const minTopup = time.Minute
		if paid < minTopup {
			return out, errors.Errorf("topup amount pays for %s, less than minimum %s", paid, minTopup)
		}
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return out, errors.Wrap(err, "")
	}
	defer tx.Rollback()

	if newVM {
		running, err := runnableVMs(ctx, tx)
		if err != nil {
			return out, errors.Wrap(err, "")
		}
		if len(running) >= s.C.VMMaxNum {
			return out, errors.Errorf("out of capacity, your transaction is not being used, and can be reused again later")
		}
	}

	if _, err := tx.ExecContext(ctx, "INSERT INTO payment (method, tx, service, serviceID) VALUES (?, ?, ?, ?)", in.Method, in.PaymentTx, serviceVM, id); err != nil {
		return out, errors.Wrap(err, "")
	}
	usageLimit := int64(paid / time.Second)
	if newVM {
		if _, err := tx.ExecContext(ctx, "INSERT INTO vm (id, usageLimit, usage, createAt) VALUES (?, ?, ?, ?)", id, usageLimit, 0, time.Now().Unix()); err != nil {
			return out, errors.Wrap(err, "")
		}
	} else {
		res, err := tx.ExecContext(ctx, "UPDATE vm SET usageLimit=usageLimit+? WHERE id=? AND usageLimit > usage", usageLimit, id)
		if err != nil {
			return out, errors.Wrap(err, "")
		}
		nrow, err := res.RowsAffected()
		if err != nil {
			return out, errors.Wrap(err, "")
		}
		if nrow != 1 {
			return out, errors.Errorf("vm %s has ended", id)
		}
	}
	if err := tx.QueryRowContext(ctx, "SELECT id, usageLimit, usage FROM vm WHERE id=?", id).Scan(&out.ID, &out.UsageLimit, &out.Usage); err != nil {
		return out, errors.Wrap(err, "")
	}

	if err := tx.Commit(); err != nil {
		return out, errors.Wrap(err, "")
	}

	if newVM {
		if err := s.vms.Put(ctx, out.ID); err != nil {
			return out, nil
		}
	}
	out.Running = (s.vms.Get(out.ID) > 0)

	return
}

func VMInfo(ctx context.Context, s *Server, in api.VMInfoIn) (out VM, err error) {
	if err := s.DB.QueryRowContext(ctx, "SELECT id, usageLimit, usage FROM vm WHERE id=?", in.ID).Scan(&out.ID, &out.UsageLimit, &out.Usage); err != nil {
		return out, errors.Wrap(err, "")
	}
	out.Running = (s.vms.Get(in.ID) > 0)
	return
}

func VMSetID(s *Server, w http.ResponseWriter, r *http.Request) {
	origin, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || origin.Host != r.Host {
		http.Error(w, "", http.StatusForbidden)
		return
	}
	vmID := r.FormValue("vmid")

	c := &http.Cookie{
		Name:     cookieNameVMID,
		Value:    vmID,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().AddDate(3, 0, 0),
	}
	http.SetCookie(w, c)
	http.Redirect(w, r, PathVMLoginPage, http.StatusSeeOther)
}

//go:embed tmpl/vmloginpage.html
var vmLoginPageHTML string
var vmLoginPageTmpl = template.Must(template.New("").Parse(vmLoginPageHTML))

func VMLoginPage(s *Server, w http.ResponseWriter, r *http.Request) {
	page := struct {
		PathVMLogin string
	}{
		PathVMLogin: PathVMLogin,
	}
	vmLoginPageTmpl.Execute(w, page)
}

func VMLogin(s *Server, w http.ResponseWriter, r *http.Request) {
	id := auth.GetToken(r, cookieNameVMID)
	if id == "" {
		http.Error(w, "no id", http.StatusBadRequest)
		return
	}

	pid := s.vms.Get(id)
	if pid <= 0 {
		var m VM
		if err := s.DB.QueryRowContext(r.Context(), "SELECT id, usageLimit, usage FROM vm WHERE id=?", id).Scan(&m.ID, &m.UsageLimit, &m.Usage); err != nil {
			if err == sql.ErrNoRows {
				http.Error(w, fmt.Sprintf("%q not found", id), http.StatusBadRequest)
			} else {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		http.Error(w, fmt.Sprintf("not running %+v", m), http.StatusInternalServerError)
		return
	}

	const (
		v5Protocol = "v5.channel.k8s.io"
		v4Protocol = "v4.channel.k8s.io"
	)
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{v5Protocol, v4Protocol}})
	if err != nil {
		// Accept has already written the error response.
		return
	}
	defer conn.CloseNow()
	if conn.Subprotocol() == "" {
		conn.Close(websocket.StatusPolicyViolation, "subprotocol must be "+v5Protocol+" or "+v4Protocol)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := vmLogin(ctx, conn, pid); err != nil {
		conn.Close(websocket.StatusInternalError, "")
		return
	}
	conn.Close(websocket.StatusNormalClosure, "")
}

func vmPaid(ctx context.Context, s *Server, in api.VMTopupIn) (time.Duration, error) {
	method, received, err := s.payment.Received(ctx, string(in.Method), in.PaymentTx, in.Signature)
	if err != nil {
		return -1, errors.Wrap(err, "")
	}
	var pricePerHour int64
	switch method {
	case api.MethodXMR:
		pricePerHour = api.VMPriceXMRPicoPerHour
	case api.MethodETH:
		pricePerHour = api.VMPriceETHWeiPerHour
	default:
		return -1, errors.Errorf("unsupported payment method %q", method)
	}

	paid := new(big.Int).Mul(received, big.NewInt(int64(time.Hour)))
	paid.Quo(paid, big.NewInt(pricePerHour))
	return time.Duration(paid.Int64()), nil
}

func nextMonday(t time.Time) time.Time {
	days := (int(time.Monday) - int(t.Weekday()) + 7) % 7
	if days == 0 {
		days = 7
	}
	return time.Date(t.Year(), t.Month(), t.Day()+days, 0, 0, 0, 0, t.Location())
}

func formatRemaining(d time.Duration) string {
	const day = 24 * time.Hour
	d = max(d, 0).Truncate(time.Minute)
	days := int(d / day)
	h := int((d % day) / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh %dm", days, h, m)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	default:
		return fmt.Sprintf("%dm", m)
	}
}

func vmLogin(parentCtx context.Context, conn *websocket.Conn, pid int) error {
	ptm, pts, err := pseudoterminal.Open()
	if err != nil {
		return errors.Wrap(err, "")
	}
	defer ptm.Close()
	defer pts.Close()

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	readC := make(chan error, 1)
	go func() {
		// readV5 has to use parentCtx because it calls conn.Read, which
		// closes conn immediately when its context is canceled.
		// Closing conn immediately would make the outer
		// conn.Close(websocket.Status...) fail.
		readC <- readV5(parentCtx, conn, ptm)
	}()
	writeC := make(chan error, 1)
	go func() {
		var err error
		defer func() { writeC <- err }()

		buf := make([]byte, 32<<10)
		buf[0] = v5Stdout
		var n int
		for {
			n, err = ptm.Read(buf[1:])
			if n > 0 {
				if err = conn.Write(ctx, websocket.MessageBinary, buf[:1+n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	execC := make(chan error, 1)
	go func() {
		vmLoginCmd := []string{"/bin/bash", "--login"}
		execC <- gvisor.Exec(ctx, pid, vmLoginCmd, pts, pts, pts, &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0})
	}()

	var execErr error
	select {
	case err := <-readC:
		return errors.Wrap(err, "")
	case err := <-writeC:
		return errors.Wrap(err, "")
	case execErr = <-execC:
	}

	// Send the shell's remaining output to the client.
	pts.Close()
	ptm.SetReadDeadline(time.Now().Add(time.Second))
	select {
	case <-time.After(5 * time.Second):
		cancel()
		<-writeC
	case <-writeC:
	}

	if ctx.Err() != nil {
		return nil
	}
	status, err := json.Marshal(v5Status(execErr))
	if err != nil {
		return errors.Wrap(err, "")
	}
	writeCtx, writeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer writeCancel()
	if err := conn.Write(writeCtx, websocket.MessageBinary, append([]byte{v5Error}, status...)); err != nil {
		return errors.Wrap(err, "")
	}
	return nil
}

// readV5 reads messages from conn, until it fails or ctx is done.
func readV5(ctx context.Context, conn *websocket.Conn, ptm *os.File) error {
	for {
		typ, msg, err := conn.Read(ctx)
		if err != nil {
			return nil
		}
		if typ != websocket.MessageBinary || len(msg) == 0 {
			return errors.Errorf("invalid message %d %q", typ, msg)
		}
		switch ch, data := msg[0], msg[1:]; ch {
		case v5Stdin:
			if _, err := ptm.Write(data); err != nil {
				return errors.Wrap(err, "")
			}
		case v5Resize:
			var size struct{ Width, Height uint16 }
			if err := json.Unmarshal(data, &size); err != nil {
				return errors.Wrapf(err, "%q", data)
			}
			if err := pseudoterminal.SetWinsize(ptm, size.Width, size.Height); err != nil {
				return errors.Wrap(err, "")
			}
		case v5Close:
			if len(data) == 1 && data[0] == v5Stdin {
				// Signal end of input to the shell, as typing Ctrl-D does.
				if _, err := ptm.Write([]byte{4}); err != nil {
					return errors.Wrap(err, "")
				}
			}
		default:
			return errors.Errorf("unknown channel %d", ch)
		}
	}
}

// v5Status returns the Kubernetes Status object reporting the result of a command.
func v5Status(execErr error) any {
	type cause struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	type details struct {
		Causes []cause `json:"causes"`
	}
	type status struct {
		Metadata struct{} `json:"metadata"`
		Status   string   `json:"status"`
		Message  string   `json:"message,omitempty"`
		Reason   string   `json:"reason,omitempty"`
		Details  *details `json:"details,omitempty"`
	}

	if execErr == nil {
		return status{Status: "Success"}
	}
	var exitErr *exec.ExitError
	if errors.As(execErr, &exitErr) && exitErr.ExitCode() > 0 {
		code := strconv.Itoa(exitErr.ExitCode())
		return status{
			Status:  "Failure",
			Message: fmt.Sprintf("command terminated with non-zero exit code: %s", code),
			Reason:  "NonZeroExitCode",
			Details: &details{Causes: []cause{{Reason: "ExitCode", Message: code}}},
		}
	}
	return status{Status: "Failure", Message: execErr.Error()}
}

type vmNanny struct {
	cfg         gvisor.Config
	granularity time.Duration

	dir string
	db  *sql.DB

	// Background goroutines handling.
	sync.RWMutex
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	m map[string]*vm

	killVMOnClose bool
}

func newVMNanny(ctx context.Context, dir string, db *sql.DB, cfg gvisor.Config, granularity time.Duration, killVMOnClose bool) (*vmNanny, error) {
	runnables, err := runnableVMs(ctx, db)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	serviceCtx, serviceCancel := context.WithCancel(context.Background())
	v := &vmNanny{
		cfg:           cfg,
		granularity:   granularity,
		dir:           dir,
		db:            db,
		ctx:           serviceCtx,
		cancel:        serviceCancel,
		m:             make(map[string]*vm),
		killVMOnClose: killVMOnClose,
	}

	v.wg.Go(v.moveOldVMsLoop)

	for _, m := range runnables {
		if err := v.Put(ctx, m.ID); err != nil {
			v.Close()
			return nil, errors.Wrap(err, "")
		}
	}

	return v, nil
}

func (v *vmNanny) Close() {
	// Ensure no future v.wg.Add calls are possible before we call wg.Wait.
	// This is achieved by setting v.ctx.Err within a mutex.Lock, since
	// wg.Add is called only in Put, which also checks v.ctx.Err.
	v.Lock()
	v.cancel()
	v.Unlock()

	v.wg.Wait()
}

func (v *vmNanny) Put(ctx context.Context, id string) error {
	firstStart := make(chan struct{})

	err := func() error {
		v.Lock()
		defer v.Unlock()

		if err := v.ctx.Err(); err != nil {
			return errors.Wrap(err, "")
		}
		if _, ok := v.m[id]; ok {
			return errors.Errorf("vm already running")
		}
		v.m[id] = &vm{runscPid: -1}
		v.wg.Go(func() {
			v.care(id, firstStart)
			v.Delete(id)
		})
		return nil
	}()
	if err != nil {
		return errors.Wrap(err, "")
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-firstStart:
	}

	return nil
}

func (v *vmNanny) Get(id string) int {
	p := v.get(id)
	if p == nil {
		return -1
	}
	return p.runscPid
}

func (v *vmNanny) get(id string) *vm {
	v.RLock()
	p := v.m[id]
	v.RUnlock()
	return p
}

func (v *vmNanny) set(id string, p *vm) {
	if p == nil {
		return
	}
	v.Lock()
	v.m[id] = p
	v.Unlock()
}

func (v *vmNanny) Delete(id string) {
	v.Lock()
	delete(v.m, id)
	v.Unlock()
}

func (v *vmNanny) care(id string, firstStart chan<- struct{}) {
	dir := filepath.Join(v.dir, id)
	vmCtx := context.Background()
	if v.killVMOnClose {
		vmCtx = v.ctx
	}

	for {
		// Find process.
		if v.get(id).runscPid <= 0 {
			retryMust(v.ctx, func() error {
				p, err := findOrStartRunsc(v.ctx, vmCtx, dir, v.cfg)
				v.set(id, p)
				return err
			})
			if v.ctx.Err() != nil {
				return
			}
			if firstStart != nil {
				close(firstStart)
				firstStart = nil
			}
		}

		// Find remaining time.
		var remaining time.Duration
		var err error
		retryMust(v.ctx, func() error {
			remaining, err = remainingTime(v.ctx, v.db, id)
			return err
		})
		if v.ctx.Err() != nil {
			return
		}
		if remaining < 0 {
			retryMust(v.ctx, func() error { return v.get(id).kill() })
			retryMust(v.ctx, func() error { return os.RemoveAll(dir) })
			v.set(id, &vm{runscPid: -1})
			return
		}
		sleepT := min(remaining+time.Second, v.granularity)

		// Sleep for sleepT, or when runsc exits.
		startT := time.Now()
		retryMust(v.ctx, func() error {
			pidCtx, cancel := context.WithTimeout(v.ctx, sleepT)
			defer cancel()
			err := <-util.PidExitChan(pidCtx, v.get(id).pid())
			if pidCtx.Err() != nil {
				return nil
			}

			if err == nil {
				v.get(id).wait()
				retryMust(v.ctx, func() error { return os.RemoveAll(dir) })
				v.set(id, &vm{runscPid: -1})
			}
			return err
		})

		// Update usage.
		var updated bool
		retryMust(v.ctx, func() error {
			err = updateUsage(v.db, id, startT)
			updated = (err == nil)
			return err
		})
		if !updated {
			updateUsage(v.db, id, startT)
		}
	}
}

func (v *vmNanny) moveOldVMsLoop() {
	for {
		moveOldVMs(v.ctx, v.db)

		select {
		case <-v.ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}

type vm struct {
	runscPid int
	cmd      *exec.Cmd
}

func (p *vm) pid() int {
	if p.cmd != nil {
		return p.cmd.Process.Pid
	}
	return p.runscPid
}

func (p *vm) kill() error {
	if p.cmd != nil {
		if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return errors.Wrap(err, "")
		}
		p.cmd.Wait()
		return nil
	}

	if err := syscall.Kill(p.runscPid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return errors.Wrap(err, "")
	}
	return nil
}

func (p *vm) wait() error {
	if p.cmd != nil {
		return p.cmd.Wait()
	}
	return nil
}

func findOrStartRunsc(ctx, vmCtx context.Context, dir string, cfg gvisor.Config) (*vm, error) {
	pid, err := findRunsc(ctx, dir)
	if err == nil {
		return &vm{runscPid: pid}, nil
	}
	if !errors.Is(err, errRunscNotFound) {
		return nil, errors.Wrap(err, "")
	}

	cmd, err := startRunsc(ctx, vmCtx, dir, cfg)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	runscPid := -1
	retryMust(ctx, func() error {
		exited, err := util.PidExited(cmd.Process.Pid)
		if err != nil {
			return errors.Wrap(err, "")
		}
		if exited {
			return nil
		}
		runscPid, err = findRunsc(ctx, dir)
		return err
	})

	return &vm{runscPid: runscPid, cmd: cmd}, nil
}

func startRunsc(ctx, vmCtx context.Context, idDir string, cfg gvisor.Config) (*exec.Cmd, error) {
	cid := time.Now().Format("20060102150405") + "_" + util.RandStr()
	dir := filepath.Join(idDir, cid)

	poststart, err := gvisor.NewPoststartListener(dir)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	defer poststart.Close()

	args, _, err := gvisor.MakeArgs(dir, cfg, poststart.Socket(), true)
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	cmd := exec.CommandContext(vmCtx, args[0], args[1:]...)
	// Block terminal signals such as Ctrl-C from reaching VMs.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, errors.Wrap(err, strings.Join(cmd.Args, " "))
	}

	// Wait for the poststart hook.
	listenCtx, cancelListen := context.WithTimeout(ctx, 30*time.Second)
	defer cancelListen()
	go func() {
		<-util.PidExitChan(listenCtx, cmd.Process.Pid)
		cancelListen()
	}()
	if err := poststart.Listen(listenCtx); err != nil {
		cmd.Process.Kill()
		waitErr := cmd.Wait()
		os.RemoveAll(dir)
		return nil, errors.Wrap(err, fmt.Sprintf("%+v", waitErr))
	}

	return cmd, nil
}

var errRunscNotFound = errors.Errorf("runsc not found")

func findRunsc(ctx context.Context, idDir string) (int, error) {
	pids, err := findAllRunsc(ctx, idDir)
	if err != nil {
		return -1, errors.Wrap(err, "")
	}
	if len(pids) == 0 {
		return -1, errRunscNotFound
	}
	// Kill all but the newest, so that only one sandbox runs.
	last := len(pids) - 1
	for _, pid := range pids[:last] {
		if err := (&vm{runscPid: pid}).kill(); err != nil {
			return -1, errors.Wrap(err, "")
		}
	}
	return pids[last], nil
}

func findAllRunsc(ctx context.Context, idDir string) ([]int, error) {
	out, err := exec.CommandContext(ctx, "ps", "x", "--sort=start_time", "-o", "pid=").Output()
	if err != nil {
		return nil, errors.Wrap(err, "")
	}

	var pids []int
	for pidStr := range strings.FieldsSeq(string(out)) {
		pid, err := strconv.Atoi(pidStr)
		if err != nil {
			return nil, errors.Wrap(err, pidStr)
		}
		// Search for `runsc ... run --bundle idDir/cid/bundle cid`.
		// This avoids the other possible `runsc exec` processes.
		// Errors mean pid is not runsc run, or has exited since ps.
		dir, err := gvisor.RunscDir(pid)
		if err != nil || filepath.Dir(dir) != idDir {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

func updateUsage(db *sql.DB, id string, startT time.Time) error {
	usage := int(math.Ceil(time.Now().Sub(startT).Seconds()))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "UPDATE vm SET usage=usage+? WHERE id=?", usage, id); err != nil {
		return errors.Wrap(err, "")
	}
	return nil
}

func remainingTime(ctx context.Context, db *sql.DB, id string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var m VM
	if err := db.QueryRowContext(ctx, "SELECT id, usageLimit, usage FROM vm WHERE id=?", id).Scan(&m.ID, &m.UsageLimit, &m.Usage); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return -1, nil
		}
		return 0, errors.Wrap(err, "")
	}
	remaining := time.Duration(m.UsageLimit-m.Usage) * time.Second
	return remaining, nil
}

func runnableVMs(ctx context.Context, db DB) ([]VM, error) {
	rows, err := db.QueryContext(ctx, "SELECT id, usageLimit, usage, createAt FROM vm WHERE usageLimit > usage")
	if err != nil {
		return nil, errors.Wrap(err, "")
	}
	defer rows.Close()

	vms := make([]VM, 0)
	for rows.Next() {
		var m VM
		var createAt int64
		if err := rows.Scan(&m.ID, &m.UsageLimit, &m.Usage, &createAt); err != nil {
			return nil, errors.Wrap(err, "")
		}
		m.CreateAt = time.Unix(createAt, 0)
		vms = append(vms, m)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Wrap(err, "")
	}
	return vms, nil
}

func retryMust(ctx context.Context, f func() error) {
	backoff := wait.Backoff{
		Duration: time.Second,
		Factor:   2,
		Jitter:   1,
		Steps:    math.MaxInt,
		Cap:      time.Minute,
	}

	var done bool
	for !done && ctx.Err() == nil {
		condition := func(ctx context.Context) (bool, error) {
			done = (f() == nil)
			return done, nil
		}
		wait.ExponentialBackoffWithContext(ctx, backoff, condition)
	}
}

func moveOldVMs(ctx context.Context, db DB) error {
	cutoff := time.Now().Add(-7 * 24 * time.Hour).Unix()

	// Read IDs of old VMs.
	ids, err := func() ([]string, error) {
		rows, err := db.QueryContext(ctx, "SELECT id FROM vm WHERE usage >= usageLimit AND createAt+usage < ?", cutoff)
		if err != nil {
			return nil, errors.Wrap(err, "")
		}
		defer rows.Close()

		ids := make([]string, 0)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, errors.Wrap(err, "")
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return nil, errors.Wrap(err, "")
		}
		return ids, nil
	}()
	if err != nil {
		return errors.Wrap(err, "")
	}

	// Move old VMs.
	for _, id := range ids {
		if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO old_vm (id, usageLimit, usage, createAt)
			SELECT id, usageLimit, usage, createAt FROM vm WHERE id=?`, id); err != nil {
			return errors.Wrap(err, id)
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM vm WHERE id=?", id); err != nil {
			return errors.Wrap(err, id)
		}
	}
	return nil
}
