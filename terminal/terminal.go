package terminal

import (
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
)

var flags = pkg_flags.GlobalConfig

var (
	configMu sync.RWMutex
	// 与 Server 端会话保留窗口对齐，网络恢复后同一会话可重新附着。
	disconnectedRetention = 30 * time.Minute
	terminalPingInterval  = 30 * time.Second
	terminalReadWait      = 75 * time.Second
	terminalWriteWait     = 10 * time.Second
	terminalMetaInterval  = 1500 * time.Millisecond

	errSessionGone = errors.New("terminal session no longer exists")
)

func getTerminalTiming() (retention, pingInterval, readWait, writeWait time.Duration) {
	configMu.RLock()
	defer configMu.RUnlock()
	return disconnectedRetention, terminalPingInterval, terminalReadWait, terminalWriteWait
}

// closeGracePeriod 是等待终端进程退出的上限，超时后强制结束。
const closeGracePeriod = 5 * time.Second

// inputWriteTimeout 是单次终端输入写入的硬上限。
//
// 前台进程停止消费输入时（例如 sleep、卡死的交互程序），PTY 输入缓冲区
// 写满后 write(2) 会一直阻塞。写入超时说明会话已经无法可靠地继续使用，
// 必须明确终止会话并回收进程与资源，而不是无限期等待。
const inputWriteTimeout = 3 * time.Second

// gracefulShutdownBudget 约束整个优雅退出阶段（Ctrl-C / Ctrl-D / exit）的
// 总时长；gracefulWriteTimeout 约束其中单次控制字符写入。
//
// 优雅退出只是"尽力而为"：一旦 PTY 不可写（例如前台进程停止消费输入），
// 立即放弃并转入强制关闭路径（进程组终止 + PTY 释放）。
const (
	gracefulShutdownBudget = 1500 * time.Millisecond
	gracefulWriteTimeout   = 250 * time.Millisecond
)

func getTerminalMetaInterval() time.Duration {
	configMu.RLock()
	defer configMu.RUnlock()
	if terminalMetaInterval <= 0 {
		return 1500 * time.Millisecond
	}
	return terminalMetaInterval
}

// StartOptions 控制新建 PTY 会话的启动选项。
type StartOptions struct {
	ShellIntegration bool
	Retention        time.Duration
	Cwd              string
}

func resolveStartWorkingDir(requested, fallback string) string {
	cleaned := strings.TrimSpace(requested)
	if cleaned == "" || strings.ContainsRune(cleaned, 0) {
		return fallback
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		log.Printf("ignoring invalid terminal cwd %q: %v", cleaned, err)
		return fallback
	}
	if !info.IsDir() {
		log.Printf("ignoring invalid terminal cwd %q: not a directory", cleaned)
		return fallback
	}
	return cleaned
}

// Terminal 接口定义平台特定的终端操作
type Terminal interface {
	Close() error
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows int) error
	Wait() error
}

type metaInspector interface {
	InspectMeta() TerminalMeta
}

// terminalImpl 封装终端和平台特定逻辑
type terminalImpl struct {
	shell            string
	cmdline          string
	workingDir       string
	shellIntegration bool
	term             Terminal
}

type terminalSession struct {
	id        string
	term      Terminal
	writer    *ptyWriter
	baseMeta  TerminalMeta
	retention time.Duration

	mu              sync.Mutex
	writeMu         sync.Mutex
	conn            *websocket.Conn
	timer           *time.Timer
	timerGen        uint64
	timerDeadline   time.Time
	browserDetached bool
	removed         bool

	teardownOnce sync.Once

	metaStop   chan struct{}
	metaNotify chan struct{}
	metaForce  bool
}

// newTerminalSession 创建一个会话并启动其唯一的 PTY 写入者。
func newTerminalSession(id string, term Terminal) *terminalSession {
	return &terminalSession{
		id:         id,
		term:       term,
		writer:     newPtyWriter(term),
		metaStop:   make(chan struct{}),
		metaNotify: make(chan struct{}, 1),
	}
}

var (
	sessionsMu sync.Mutex
	sessions   = make(map[string]*terminalSession)
)

// StartTerminal keeps a PTY alive briefly after its WebSocket drops. A new
// connection with the same request ID reattaches the existing shell.
func StartTerminal(conn *websocket.Conn, requestID string) bool {
	return StartTerminalWithOptions(conn, requestID, StartOptions{ShellIntegration: true})
}

// StartTerminalWithOptions starts a new PTY session with explicit launch options
// or reattaches to an existing active session with the same request ID.
func StartTerminalWithOptions(conn *websocket.Conn, requestID string, opts StartOptions) bool {
	return startTerminal(conn, requestID, opts, true)
}

// ReattachTerminal reattaches an existing PTY session without spawning a new
// shell if the local session already exited or expired.
func ReattachTerminal(conn *websocket.Conn, requestID string) bool {
	return startTerminal(conn, requestID, StartOptions{ShellIntegration: true}, false)
}

func startTerminal(conn *websocket.Conn, requestID string, opts StartOptions, allowCreate bool) bool {
	if flags.DisableWebSsh {
		notifyTerminate(conn)
		_ = conn.Close()
		return false
	}
	if requestID == "" {
		notifyTerminate(conn)
		_ = conn.Close()
		return false
	}

	session, firstConnection, err := acquireSession(requestID, conn, opts, allowCreate)
	if err != nil {
		notifyTerminate(conn)
		_ = conn.Close()
		return false
	}
	if firstConnection {
		go session.readOutput()
		go session.watchMeta()
	} else {
		session.triggerMeta(true)
	}

	session.handleInput(conn)
	_ = conn.Close()
	session.mu.Lock()
	retry := !session.removed
	session.mu.Unlock()
	return retry
}

// HasSession reports whether a local PTY session with requestID is still alive.
func HasSession(requestID string) bool {
	if requestID == "" {
		return false
	}
	sessionsMu.Lock()
	session := sessions[requestID]
	sessionsMu.Unlock()
	if session == nil {
		return false
	}
	session.mu.Lock()
	alive := !session.removed
	session.mu.Unlock()
	return alive
}

// SessionDeadline returns the current retention deadline of a suspended local
// session, if a retention timer is active.
func SessionDeadline(requestID string) (time.Time, bool) {
	if requestID == "" {
		return time.Time{}, false
	}
	sessionsMu.Lock()
	session := sessions[requestID]
	sessionsMu.Unlock()
	if session == nil {
		return time.Time{}, false
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.removed || session.timerDeadline.IsZero() {
		return time.Time{}, false
	}
	return session.timerDeadline, true
}

// CloseSession terminates a local PTY session by requestID (e.g. when the
// server rejects reconnect with 404).
func CloseSession(requestID string) {
	if requestID == "" {
		return
	}
	sessionsMu.Lock()
	session := sessions[requestID]
	sessionsMu.Unlock()
	if session != nil {
		closeSession(requestID, session, false)
	}
}

func acquireSession(requestID string, conn *websocket.Conn, opts StartOptions, allowCreate bool) (*terminalSession, bool, error) {
	sessionsMu.Lock()
	var orphan *terminalSession
	session := sessions[requestID]
	firstConnection := false
	if session == nil {
		if !allowCreate {
			sessionsMu.Unlock()
			return nil, false, errSessionGone
		}
		sessionsMu.Unlock()

		impl, err := newTerminalImpl(opts)
		if err != nil {
			return nil, false, err
		}
		candidate := newTerminalSession(requestID, impl.term)
		candidate.retention = opts.Retention
		candidate.baseMeta = TerminalMeta{
			Shell:            impl.shell,
			Cmdline:          impl.cmdline,
			Cwd:              impl.workingDir,
			ShellIntegration: impl.shellIntegration,
		}

		sessionsMu.Lock()
		if sessions[requestID] != nil {
			// 竞态：另一个连接已经创建了同 ID 的会话，候选会话立即回收。
			session = sessions[requestID]
			orphan = candidate
		} else {
			sessions[requestID] = candidate
			session = candidate
			firstConnection = true
		}
	}

	session.mu.Lock()
	if session.removed {
		session.mu.Unlock()
		sessionsMu.Unlock()
		if orphan != nil {
			go orphan.teardown()
		}
		return nil, false, errSessionGone
	}
	// 如果已知浏览器处于断开挂起态，重连服务端后不取消本地保留倒计时，
	// 直到收到浏览器恢复信号（ready / resize / heartbeat / 输入）再取消。
	if !session.browserDetached {
		session.stopTimerLocked()
	}
	oldConn := session.conn
	session.conn = conn
	session.mu.Unlock()
	sessionsMu.Unlock()

	if orphan != nil {
		go orphan.teardown()
	}

	if oldConn != nil && oldConn != conn {
		_ = oldConn.Close()
	}
	return session, firstConnection, nil
}

func startConnKeepalive(conn *websocket.Conn) (stop func(), refreshReadDeadline func()) {
	if conn == nil {
		return func() {}, func() {}
	}
	_, pingInterval, readWait, writeWait := getTerminalTiming()
	refresh := func() {
		_ = conn.SetReadDeadline(time.Now().Add(readWait))
	}
	refresh()
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(readWait))
	})
	conn.SetPingHandler(func(data string) error {
		if err := conn.SetReadDeadline(time.Now().Add(readWait)); err != nil {
			return err
		}
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeWait))
	})

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
					// Ping 写超时说明底层写已被背压卡死：主动关闭连接，
					// 中断阻塞中的数据帧写并触发读循环退出，避免会话半死不活。
					_ = conn.Close()
					return
				}
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() { close(done) })
	}, refresh
}

func (s *terminalSession) handleInput(conn *websocket.Conn) {
	stopKeepalive, refreshReadDeadline := startConnKeepalive(conn)
	defer stopKeepalive()

	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			s.detach(conn)
			return
		}
		refreshReadDeadline()

		if messageType == websocket.BinaryMessage {
			s.markBrowserActive()
			s.writeInput(data)
			continue
		}

		cmd, ok := parseControl(data)
		if !ok {
			s.markBrowserActive()
			s.writeInput(data)
			continue
		}
		switch cmd.Type {
		case controlTypeReady:
			s.markBrowserActive()
			s.triggerMeta(true)
		case controlTypeResize:
			s.markBrowserActive()
			if cmd.Cols > 0 && cmd.Rows > 0 {
				_ = s.term.Resize(cmd.Cols, cmd.Rows)
			}
		case "input":
			s.markBrowserActive()
			if cmd.Input != "" {
				s.writeInput([]byte(cmd.Input))
			}
		case controlTypeTerminate, "close":
			// 服务端要求结束会话：这是终态，不重连。
			closeSession(s.id, s, false)
			return
		case controlTypeAbort:
			// 浏览器一侧掉线：保持当前 WS 连接在线等待恢复或服务端 terminate，
			// 同时在本地按固定保留窗口兜底计时（兼容旧版服务端），避免先断再重连引发续期循环。
			s.markBrowserDetached()
		case controlTypeHeartbeat:
			s.markBrowserActive()
			if cmd.ID != "" {
				_ = s.writeJSON(conn, controlMessage{Type: controlTypeHeartbeat, ID: cmd.ID})
			}
		}
		// 未知控制消息按前向兼容忽略，绝不写进 PTY。
	}
}

// writeInput 将终端输入交给会话唯一的 PTY 写入者，并施加硬超时。
//
// 写入失败或超时时说明前台进程已经停止消费输入，PTY 写入处于阻塞状态，
// 会话不再可靠：立即整体回收（终止进程组、释放 PTY、回收写入者）。
// 结果未知的输入绝不重放，避免命令被重复执行。
func (s *terminalSession) writeInput(data []byte) {
	if len(data) == 0 {
		return
	}
	if _, err := s.writer.write(data, inputWriteTimeout); err != nil {
		// 写入不可用说明前台进程已停止消费输入，会话不再可靠：
		// 通知浏览器并立即整体回收。
		closeSession(s.id, s, true)
	}
}

func (s *terminalSession) readOutput() {
	buf := make([]byte, 4096)
	for {
		n, err := s.term.Read(buf)
		if err != nil {
			// PTY 结束（用户 exit、进程被杀等）：这是正常终止，明确告诉
			// 服务端不要等重连，而不是留下一根静默断掉的连接。
			closeSession(s.id, s, true)
			return
		}

		s.mu.Lock()
		conn := s.conn
		s.mu.Unlock()
		if conn == nil {
			continue
		}
		if err := s.writeMessage(conn, websocket.BinaryMessage, buf[:n]); err != nil {
			s.detach(conn)
			continue
		}
	}
}

func (s *terminalSession) ensureMetaChansLocked() (stopCh chan struct{}, notifyCh chan struct{}) {
	if s.metaStop == nil {
		s.metaStop = make(chan struct{})
	}
	if s.metaNotify == nil {
		s.metaNotify = make(chan struct{}, 1)
	}
	return s.metaStop, s.metaNotify
}

func (s *terminalSession) stopMetaLocked() {
	if s.metaStop != nil {
		select {
		case <-s.metaStop:
		default:
			close(s.metaStop)
		}
	}
}

func (s *terminalSession) triggerMeta(force bool) {
	s.mu.Lock()
	if s.removed {
		s.mu.Unlock()
		return
	}
	_, notifyCh := s.ensureMetaChansLocked()
	if force {
		s.metaForce = true
	}
	s.mu.Unlock()

	select {
	case notifyCh <- struct{}{}:
	default:
	}
}

func (s *terminalSession) collectMeta() TerminalMeta {
	if inspector, ok := s.term.(metaInspector); ok {
		return inspector.InspectMeta()
	}
	return s.baseMeta
}

func (s *terminalSession) sendMetaIfNeeded(force bool, lastSent *TerminalMeta, hasSent *bool) {
	meta := s.collectMeta()

	s.mu.Lock()
	if s.removed {
		s.mu.Unlock()
		return
	}
	conn := s.conn
	detached := s.browserDetached
	s.mu.Unlock()

	if conn == nil || detached {
		return
	}
	if *hasSent && !force && meta == *lastSent {
		return
	}
	if err := s.writeJSON(conn, controlMessage{Type: controlTypeMeta, Meta: &meta}); err != nil {
		return
	}
	*lastSent = meta
	*hasSent = true
}

func (s *terminalSession) watchMeta() {
	s.mu.Lock()
	if s.removed {
		s.mu.Unlock()
		return
	}
	stopCh, notifyCh := s.ensureMetaChansLocked()
	s.mu.Unlock()

	var lastSent TerminalMeta
	hasSent := false
	s.sendMetaIfNeeded(true, &lastSent, &hasSent)

	ticker := time.NewTicker(getTerminalMetaInterval())
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-notifyCh:
			s.mu.Lock()
			force := s.metaForce
			s.metaForce = false
			s.mu.Unlock()
			s.sendMetaIfNeeded(force, &lastSent, &hasSent)
		case <-ticker.C:
			s.mu.Lock()
			force := s.metaForce
			s.metaForce = false
			s.mu.Unlock()
			s.sendMetaIfNeeded(force, &lastSent, &hasSent)
		}
	}
}

func (s *terminalSession) writeMessage(conn *websocket.Conn, messageType int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// 数据帧写会覆写底层 net.Conn 写截止：必须在持有 writeMu 期间显式设置
	// 有限写超时，否则半开连接/TCP 零窗口背压会让 writeMu 被无限期占用，
	// 阻塞到期清理与终止通知，最终泄漏 PTY 与协程。
	_, _, _, writeWait := getTerminalTiming()
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	return conn.WriteMessage(messageType, data)
}

func (s *terminalSession) writeJSON(conn *websocket.Conn, v interface{}) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, _, _, writeWait := getTerminalTiming()
	_ = conn.SetWriteDeadline(time.Now().Add(writeWait))
	return conn.WriteJSON(v)
}

func (s *terminalSession) startTimerLocked(retention time.Duration) {
	if s.timer != nil || s.removed {
		return
	}
	s.timerGen++
	gen := s.timerGen
	s.timerDeadline = time.Now().Add(retention)
	s.timer = time.AfterFunc(retention, func() {
		closeSessionWithGen(s.id, s, true, &gen)
	})
}

func (s *terminalSession) stopTimerLocked() {
	s.timerGen++
	s.timerDeadline = time.Time{}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
}

func (s *terminalSession) retentionDuration() time.Duration {
	if s != nil && s.retention > 0 {
		return s.retention
	}
	retention, _, _, _ := getTerminalTiming()
	return retention
}

func (s *terminalSession) markBrowserDetached() {
	retention := s.retentionDuration()
	s.mu.Lock()
	if !s.removed {
		s.browserDetached = true
		s.startTimerLocked(retention)
	}
	s.mu.Unlock()
}

func (s *terminalSession) markBrowserActive() {
	s.mu.Lock()
	if !s.removed {
		s.browserDetached = false
		s.stopTimerLocked()
	}
	s.mu.Unlock()
}

// detach 保留 PTY，等待服务端用同一个 request_id 重连回来。
// 超过保留窗口仍未重连则清理；若已在挂起倒计时中则不重置截止时间。
func (s *terminalSession) detach(conn *websocket.Conn) {
	retention := s.retentionDuration()
	s.mu.Lock()
	if s.removed || s.conn != conn {
		s.mu.Unlock()
		return
	}
	s.conn = nil
	s.startTimerLocked(retention)
	s.mu.Unlock()
	_ = conn.Close()
}

func closeSession(requestID string, expected *terminalSession, notifyPeer bool) {
	closeSessionWithGen(requestID, expected, notifyPeer, nil)
}

// closeSessionWithGen 在 sessionsMu -> session.mu 一致锁序的同一临界区内
// 核验会话身份、存活状态及（可选）定时器世代，核验通过后立即提交
// removed 并删除 map 项，随后才释放锁执行网络/PTY 关闭 I/O。
// 定时器到期回调必须传入触发时的世代：浏览器在到期边界恢复会话后
// timerGen 已递增，旧世代回调绝不允许误杀已恢复的会话。
func closeSessionWithGen(requestID string, expected *terminalSession, notifyPeer bool, expectedGen *uint64) {
	if expected == nil {
		return
	}
	sessionsMu.Lock()
	session := sessions[requestID]
	if session != expected {
		sessionsMu.Unlock()
		return
	}
	session.mu.Lock()
	if session.removed ||
		(expectedGen != nil && (session.timerGen != *expectedGen || session.timer == nil)) {
		session.mu.Unlock()
		sessionsMu.Unlock()
		return
	}
	session.removed = true
	session.stopTimerLocked()
	session.stopMetaLocked()
	conn := session.conn
	session.conn = nil
	delete(sessions, requestID)
	session.mu.Unlock()
	sessionsMu.Unlock()

	if conn != nil {
		if notifyPeer {
			// terminate 通知失败/超时不允许阻塞 conn.Close 与 PTY 释放：
			// writeJSON 持有 writeMu 且有有限写超时兜底。
			_ = session.writeJSON(conn, controlMessage{Type: controlTypeTerminate})
		}
		_ = conn.Close()
	}
	session.teardown()
}

// teardown 是会话的最终回收路径，顺序固定：
//
//  1. 有界的优雅退出（Ctrl-C / Ctrl-D / exit），总时长受预算约束；
//  2. 强制关闭终端：终止进程组、必要时 SIGKILL，并主动释放 PTY 主描述符
//     —— 释放 PTY 同时解除写入者可能阻塞中的底层 Write；
//  3. 停止并等待写入者退出，保证不遗留后台写入协程。
//
// 三个步骤都有时间上限，因此即使 PTY 完全写不动，关闭也能在有限时间内完成。
func (s *terminalSession) teardown() {
	s.teardownOnce.Do(func() {
		gracefulShutdown(s)
		_ = s.term.Close()
		if s.writer != nil {
			s.writer.stopAndWait(closeGracePeriod)
		}
	})
}

// gracefulShutdown 尝试让 shell 自行退出（Ctrl-C ×3、Ctrl-D、exit）。
//
// 每次写入和整个阶段都有时间上限：PTY 不可写（例如前台进程停止消费输入，
// 写入一直阻塞）时立即放弃，转入 teardown 的强制关闭路径。
func gracefulShutdown(s *terminalSession) {
	// 没有写入者的会话（例如测试里直接构造的会话）无法发送控制字符，
	// 直接进入强制关闭路径。
	if s.writer == nil {
		return
	}
	deadline := time.Now().Add(gracefulShutdownBudget)

	writeControl := func(data []byte) bool {
		timeout := time.Until(deadline)
		if timeout <= 0 {
			return false
		}
		if timeout > gracefulWriteTimeout {
			timeout = gracefulWriteTimeout
		}
		_, err := s.writer.write(data, timeout)
		return err == nil
	}

	sleepBounded := func(d time.Duration) bool {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		if d > remaining {
			d = remaining
		}
		time.Sleep(d)
		return true
	}

	for i := 0; i < 3; i++ {
		if !writeControl([]byte{3}) {
			return
		}
		if !sleepBounded(50 * time.Millisecond) {
			return
		}
	}
	if !sleepBounded(200 * time.Millisecond) {
		return
	}
	_ = writeControl([]byte{4})
	if !sleepBounded(100 * time.Millisecond) {
		return
	}
	_ = writeControl([]byte("exit\n"))
	sleepBounded(100 * time.Millisecond)
}
