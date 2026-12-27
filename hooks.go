package fiber

import (
	"slices"
	"sync/atomic"

	"github.com/gofiber/fiber/v3/log"
)

type (
	// OnRouteHandler defines the hook signature invoked whenever a route is registered.
	OnRouteHandler = func(Route) error
	// OnNameHandler shares the OnRouteHandler signature for route naming callbacks.
	OnNameHandler = OnRouteHandler
	// OnGroupHandler defines the hook signature invoked whenever a group is registered.
	OnGroupHandler = func(Group) error
	// OnGroupNameHandler shares the OnGroupHandler signature for group naming callbacks.
	OnGroupNameHandler = OnGroupHandler
	// OnListenHandler runs when the application begins listening and receives the listener details.
	OnListenHandler = func(ListenData) error
	// OnPreStartupMessageHandler runs before Fiber prints the startup banner.
	OnPreStartupMessageHandler = func(*PreStartupMessageData) error
	// OnPostStartupMessageHandler runs after Fiber prints (or skips) the startup banner.
	OnPostStartupMessageHandler = func(*PostStartupMessageData) error
	// OnPreShutdownHandler runs before the application shuts down.
	OnPreShutdownHandler = func() error
	// OnPostShutdownHandler runs after shutdown and receives the shutdown result.
	OnPostShutdownHandler = func(error) error
	// OnForkHandler runs in the prefork master process each time it starts a child process and receives that child's PID.
	OnForkHandler = func(int) error
	// OnMountHandler runs after a sub-application mounts to a parent and receives the parent app reference.
	OnMountHandler = func(*App) error
	// OnBindHandler runs for each call of a Bind method, before the method decodes anything, and receives the
	// request's context and what the method was asked to bind.
	OnBindHandler = func(c Ctx, data BindData)
	// OnEncodeHandler runs after JSON, XML, CBOR or MsgPack has written a value to the response. It receives the
	// request's context and what was encoded.
	OnEncodeHandler = func(c Ctx, data EncodeData)
	// OnResponseHandler runs once for each request that reached the router, when its response is complete. It receives
	// the request's context.
	OnResponseHandler = func(c Ctx)
	// OnReadHandler runs each time a value is about to be read from the request by name. It receives the request's
	// context and what is read.
	OnReadHandler = func(c Ctx, data ReadData)
)

// readHookInUse is set once any app has an OnRead handler. Until then the function Params calls nothing but c.Params.
var readHookInUse atomic.Bool

// Hooks is a struct to use it with App.
type Hooks struct {
	// Embed app
	app *App

	// onBind is read on every bind, without a lock, and replaced as a whole when a handler is added.
	onBind atomic.Pointer[[]OnBindHandler]
	// onEncode is read on every encode, in the same way.
	onEncode atomic.Pointer[[]OnEncodeHandler]
	// onResponse is read once for each request, in the same way.
	onResponse atomic.Pointer[[]OnResponseHandler]
	// onRead is read on every read of a named value, in the same way.
	onRead atomic.Pointer[[]OnReadHandler]

	// Hooks
	onRoute        []OnRouteHandler
	onName         []OnNameHandler
	onGroup        []OnGroupHandler
	onGroupName    []OnGroupNameHandler
	onListen       []OnListenHandler
	onPreStartup   []OnPreStartupMessageHandler
	onPostStartup  []OnPostStartupMessageHandler
	onPreShutdown  []OnPreShutdownHandler
	onPostShutdown []OnPostShutdownHandler
	onFork         []OnForkHandler
	onMount        []OnMountHandler
}

type StartupMessageLevel int

const (
	// StartupMessageLevelInfo represents informational startup message entries.
	StartupMessageLevelInfo StartupMessageLevel = iota
	// StartupMessageLevelWarning represents warning startup message entries.
	StartupMessageLevelWarning
	// StartupMessageLevelError represents error startup message entries.
	StartupMessageLevelError
)

const errString = "ERROR"

// startupMessageEntry represents a single line of startup message information.
type startupMessageEntry struct {
	key      string
	title    string
	value    string
	priority int
	level    StartupMessageLevel
}

// ListenData contains the listener metadata provided to OnListenHandler.
type ListenData struct {
	ColorScheme Colors
	Host        string
	Port        string
	Version     string
	AppName     string

	ChildPIDs []int

	HandlerCount int
	ProcessCount int
	PID          int

	TLS     bool
	Prefork bool
}

// PreStartupMessageData contains metadata exposed to OnPreStartupMessage hooks.
type PreStartupMessageData struct {
	*ListenData

	// BannerHeader allows overriding the ASCII art banner displayed at startup.
	BannerHeader string

	entries []startupMessageEntry

	// PreventDefault, when set to true, suppresses the default startup message.
	PreventDefault bool
}

// AddInfo adds an informational entry to the startup message with "INFO" label.
func (sm *PreStartupMessageData) AddInfo(key, title, value string, priority ...int) {
	pri := -1
	if len(priority) > 0 {
		pri = priority[0]
	}

	sm.addEntry(key, title, value, pri, StartupMessageLevelInfo)
}

// AddWarning adds a warning entry to the startup message with "WARN" label.
func (sm *PreStartupMessageData) AddWarning(key, title, value string, priority ...int) {
	pri := -1
	if len(priority) > 0 {
		pri = priority[0]
	}

	sm.addEntry(key, title, value, pri, StartupMessageLevelWarning)
}

// AddError adds an error entry to the startup message with "ERROR" label.
func (sm *PreStartupMessageData) AddError(key, title, value string, priority ...int) {
	pri := -1
	if len(priority) > 0 {
		pri = priority[0]
	}

	sm.addEntry(key, title, value, pri, StartupMessageLevelError)
}

// EntryKeys returns all entry keys currently present in the startup message.
func (sm *PreStartupMessageData) EntryKeys() []string {
	keys := make([]string, 0, len(sm.entries))
	for _, entry := range sm.entries {
		keys = append(keys, entry.key)
	}
	return keys
}

// ResetEntries removes all existing entries from the startup message.
func (sm *PreStartupMessageData) ResetEntries() {
	sm.entries = sm.entries[:0]
}

// DeleteEntry removes a specific entry from the startup message by its key.
func (sm *PreStartupMessageData) DeleteEntry(key string) {
	if sm.entries == nil {
		return
	}

	for i, entry := range sm.entries {
		if entry.key == key {
			sm.entries = append(sm.entries[:i], sm.entries[i+1:]...)
			return
		}
	}
}

func (sm *PreStartupMessageData) addEntry(key, title, value string, priority int, level StartupMessageLevel) {
	if sm.entries == nil {
		sm.entries = make([]startupMessageEntry, 0, 8)
	}

	for i, entry := range sm.entries {
		if entry.key != key {
			continue
		}

		sm.entries[i].value = value
		sm.entries[i].title = title
		sm.entries[i].level = level
		sm.entries[i].priority = priority
		return
	}

	sm.entries = append(sm.entries, startupMessageEntry{
		key:      key,
		title:    title,
		value:    value,
		priority: priority,
		level:    level,
	})
}

func newPreStartupMessageData(listenData *ListenData) *PreStartupMessageData {
	return &PreStartupMessageData{ListenData: listenData}
}

// PostStartupMessageData contains metadata exposed to OnPostStartupMessage hooks.
type PostStartupMessageData struct {
	*ListenData

	// Disabled indicates whether the startup message was disabled via configuration.
	Disabled bool

	// IsChild indicates whether the current process is a child in prefork mode.
	IsChild bool

	// Prevented indicates whether the startup message was suppressed by a pre-startup hook using PreventDefault property.
	Prevented bool
}

func newPostStartupMessageData(listenData *ListenData, disabled, isChild, prevented bool) *PostStartupMessageData {
	clone := *listenData
	if len(listenData.ChildPIDs) > 0 {
		clone.ChildPIDs = slices.Clone(listenData.ChildPIDs)
	}

	return &PostStartupMessageData{
		ListenData: &clone,
		Disabled:   disabled,
		IsChild:    isChild,
		Prevented:  prevented,
	}
}

func newHooks(app *App) *Hooks {
	return &Hooks{
		app:            app,
		onRoute:        make([]OnRouteHandler, 0),
		onGroup:        make([]OnGroupHandler, 0),
		onGroupName:    make([]OnGroupNameHandler, 0),
		onName:         make([]OnNameHandler, 0),
		onListen:       make([]OnListenHandler, 0),
		onPreStartup:   make([]OnPreStartupMessageHandler, 0),
		onPostStartup:  make([]OnPostStartupMessageHandler, 0),
		onPreShutdown:  make([]OnPreShutdownHandler, 0),
		onPostShutdown: make([]OnPostShutdownHandler, 0),
		onFork:         make([]OnForkHandler, 0),
		onMount:        make([]OnMountHandler, 0),
	}
}

// OnRoute is a hook to execute user functions on each route registration.
// Also you can get route properties by route parameter.
func (h *Hooks) OnRoute(handler ...OnRouteHandler) {
	h.app.mutex.Lock()
	h.onRoute = append(h.onRoute, handler...)
	h.app.mutex.Unlock()
}

// OnName is a hook to execute user functions on each route naming.
// Also you can get route properties by route parameter.
//
// WARN: OnName only works with naming routes, not groups.
func (h *Hooks) OnName(handler ...OnNameHandler) {
	h.app.mutex.Lock()
	h.onName = append(h.onName, handler...)
	h.app.mutex.Unlock()
}

// OnGroup is a hook to execute user functions on each group registration.
// Also you can get group properties by group parameter.
func (h *Hooks) OnGroup(handler ...OnGroupHandler) {
	h.app.mutex.Lock()
	h.onGroup = append(h.onGroup, handler...)
	h.app.mutex.Unlock()
}

// OnGroupName is a hook to execute user functions on each group naming.
// Also you can get group properties by group parameter.
//
// WARN: OnGroupName only works with naming groups, not routes.
func (h *Hooks) OnGroupName(handler ...OnGroupNameHandler) {
	h.app.mutex.Lock()
	h.onGroupName = append(h.onGroupName, handler...)
	h.app.mutex.Unlock()
}

// OnListen is a hook to execute user functions on Listen or Listener.
func (h *Hooks) OnListen(handler ...OnListenHandler) {
	h.app.mutex.Lock()
	h.onListen = append(h.onListen, handler...)
	h.app.mutex.Unlock()
}

// OnPreStartupMessage is a hook to execute user functions before the startup message is printed.
func (h *Hooks) OnPreStartupMessage(handler ...OnPreStartupMessageHandler) {
	h.app.mutex.Lock()
	h.onPreStartup = append(h.onPreStartup, handler...)
	h.app.mutex.Unlock()
}

// OnPostStartupMessage is a hook to execute user functions after the startup message is printed (or skipped).
func (h *Hooks) OnPostStartupMessage(handler ...OnPostStartupMessageHandler) {
	h.app.mutex.Lock()
	h.onPostStartup = append(h.onPostStartup, handler...)
	h.app.mutex.Unlock()
}

// OnPreShutdown is a hook to execute user functions before Shutdown.
func (h *Hooks) OnPreShutdown(handler ...OnPreShutdownHandler) {
	h.app.mutex.Lock()
	h.onPreShutdown = append(h.onPreShutdown, handler...)
	h.app.mutex.Unlock()
}

// OnPostShutdown is a hook to execute user functions after Shutdown.
func (h *Hooks) OnPostShutdown(handler ...OnPostShutdownHandler) {
	h.app.mutex.Lock()
	h.onPostShutdown = append(h.onPostShutdown, handler...)
	h.app.mutex.Unlock()
}

// OnFork is a hook to execute user functions in the prefork master process each time it starts a child process,
// including a child it starts again after a crash. The handler receives the PID of that child; the children do not run it.
func (h *Hooks) OnFork(handler ...OnForkHandler) {
	h.app.mutex.Lock()
	h.onFork = append(h.onFork, handler...)
	h.app.mutex.Unlock()
}

// OnMount is a hook to execute user function after mounting process.
// The mount event is fired when sub-app is mounted on a parent app. The parent app is passed as a parameter.
// It works for app and group mounting.
func (h *Hooks) OnMount(handler ...OnMountHandler) {
	h.app.mutex.Lock()
	h.onMount = append(h.onMount, handler...)
	h.app.mutex.Unlock()
}

// OnBind is a hook to execute user functions on each call of a Bind method of a request the app serves: Header,
// Cookie, Query, URI, Body, JSON, XML, Form, CBOR, MsgPack and All, but not Custom and RespHeader. It runs before
// the method decodes anything, so a bind that fails is reported too, and once per call: Body and All do not report
// again for the methods they bind with, and Body not for the binds of a custom binder it runs, which are reported
// when Custom runs the binder. The binds a handler makes with the context it receives are not reported. It runs on
// the request's goroutine, for every request, so keep it cheap. Register it during setup; a nil handler is ignored.
func (h *Hooks) OnBind(handler ...OnBindHandler) {
	addRequestHandlers(h.app, &h.onBind, handler)
	if h.onBind.Load() != nil {
		h.app.tellsReader.Store(true)
	}
}

// OnEncode is a hook to execute user functions each time JSON, XML, CBOR or MsgPack writes a value to the response of a
// request the app serves. It runs once per call, after the body and the Content-Type are written, so an encode that
// fails is not reported. JSONP does not run it, because its body is a script, and neither do the methods that send
// text, bytes, files or streams. What a handler of the hook encodes with the context it receives is not reported
// either.
//
// It runs on the request's goroutine for every request, so keep it cheap. Register it during setup; a nil handler is
// ignored.
func (h *Hooks) OnEncode(handler ...OnEncodeHandler) {
	addRequestHandlers(h.app, &h.onEncode, handler)
}

// OnResponse is a hook to execute user functions once for each request that reached the router, whether a route
// handler, a Use handler or the ErrorHandler answered it. That includes requests for an unmatched path or method. The
// response is complete but not yet written, so a handler sees the final status, headers and body and can still change
// them.
//
// If the body is a stream, it has not been produced yet. Check c.Response().IsBodyStream() before reading the body:
// c.Response().Body() reads a stream to its end, and a stream of server-sent events may never end.
//
// The hook does not run when the server refuses a request before routing it, for example because it is malformed or
// exceeds BodyLimit. It also does not run when a timeout has answered, as the timeout middleware does, because the
// handler may still be writing the response.
//
// It runs on the request's goroutine for every request, so keep it cheap. It runs outside the recover middleware, so a
// panic in it ends the program. Register it during setup; a nil handler is ignored.
func (h *Hooks) OnResponse(handler ...OnResponseHandler) {
	addRequestHandlers(h.app, &h.onResponse, handler)
}

// runOnResponse runs the OnResponse handlers once the response of the request on c is complete. It skips a request that
// a timeout has answered, because the server then sends a separate response and the handler may still be writing the
// one of c.
func runOnResponse(c Ctx, handlers []OnResponseHandler) {
	if c.RequestCtx().LastTimeoutErrorResponse() != nil {
		return
	}
	if c.App().tellsReader.Load() {
		c.leaveRoute()
	}
	for _, handler := range handlers {
		handler(c)
	}
}

// OnRead is a hook to execute user functions each time a value is read from a request by name, with Params, Query, Get,
// Cookies, FormValue or FormFile of Ctx, or with the functions Params, Query and GetReqHeader, which also tell the type
// the value is parsed into. It runs once per call, before the value is read, so a value that the request does not have
// is reported too.
//
// It does not report:
//
//   - methods that return every value, such as Queries, or that read one fixed header, such as UserAgent;
//   - c.Bind(), which has its own hook, OnBind;
//   - reads by Fiber itself, except in its middleware;
//   - reads by a handler of the hook with the context it receives;
//   - reads after a timeout has answered the request.
//
// It runs for every request, on the goroutine that reads, so keep it cheap. With a handler registered, do not read from
// the context in a goroutine while the handler that started it calls Next, because that is a data race. If two
// goroutines read at the same moment, one of the reads may go unreported. Register it during setup; a nil handler is
// ignored.
func (h *Hooks) OnRead(handler ...OnReadHandler) {
	addRequestHandlers(h.app, &h.onRead, handler)
	if h.onRead.Load() != nil {
		readHookInUse.Store(true)
		h.app.tellsReader.Store(true)
	}
}

// requestHandler is a handler of a hook that runs while requests are served.
type requestHandler interface {
	OnBindHandler | OnEncodeHandler | OnResponseHandler | OnReadHandler
}

// addRequestHandlers registers handlers of a hook that runs while requests are served, and leaves out nil ones.
// Requests read the handlers without a lock.
func addRequestHandlers[H requestHandler](app *App, registered *atomic.Pointer[[]H], added []H) {
	app.mutex.Lock()
	defer app.mutex.Unlock()

	var current []H
	if handlers := registered.Load(); handlers != nil {
		current = *handlers
	}
	// Requests may be reading the current slice, so it is replaced and never written to.
	next := make([]H, 0, len(current)+len(added))
	next = append(next, current...)
	for _, fn := range added {
		if fn != nil {
			next = append(next, fn)
		}
	}
	if len(next) > len(current) {
		registered.Store(&next)
	}
}

func (h *Hooks) executeOnRouteHooks(route *Route) error {
	return h.runRouteHooks(route, func(h *Hooks) []OnRouteHandler { return h.onRoute })
}

func (h *Hooks) executeOnNameHooks(route *Route) error {
	return h.runRouteHooks(route, func(h *Hooks) []OnNameHandler { return h.onName })
}

// runRouteHooks gives each handler a copy of route as the outermost app serves it, under the mount path.
func (h *Hooks) runRouteHooks(route *Route, handlersOf func(*Hooks) []OnRouteHandler) error {
	if route == nil {
		return nil
	}

	// Read the hook list under the lock; the hooks run without it.
	h.app.mutex.Lock()
	handlers := handlersOf(h)
	h.app.mutex.Unlock()

	cloned := *route
	if server, mountPath := h.app.servedBy(); mountPath != "" {
		// As the start that expands the mount does, so Path, Params and URL agree with the route served then.
		// The copy matches no request: its regex() patterns are left uncompiled.
		var uncompiled []*deferredConstraint
		server.addPrefixToRoute(mountPath, &cloned, &deferringRegexHandler{pending: &uncompiled}, nil)
	}

	for _, v := range handlers {
		if err := v(cloned); err != nil {
			return err
		}
	}

	return nil
}

// runGroupHooks gives each handler the group with its prefix under the mount path.
//
//nolint:gocritic // hugeParam: the hook API passes the Group by value.
func (h *Hooks) runGroupHooks(group Group, handlersOf func(*Hooks) []OnGroupHandler) error {
	h.app.mutex.Lock()
	handlers := handlersOf(h)
	h.app.mutex.Unlock()

	if _, mountPath := h.app.servedBy(); mountPath != "" {
		group.Prefix = getGroupPath(mountPath, group.Prefix)
	}
	for _, v := range handlers {
		if err := v(group); err != nil {
			return err
		}
	}
	return nil
}

//nolint:gocritic // hugeParam: the hook API passes the Group by value.
func (h *Hooks) executeOnGroupHooks(group Group) error {
	return h.runGroupHooks(group, func(h *Hooks) []OnGroupHandler { return h.onGroup })
}

//nolint:gocritic // hugeParam: the hook API passes the Group by value.
func (h *Hooks) executeOnGroupNameHooks(group Group) error {
	return h.runGroupHooks(group, func(h *Hooks) []OnGroupNameHandler { return h.onGroupName })
}

func (h *Hooks) executeOnListenHooks(listenData *ListenData) error {
	for _, v := range h.onListen {
		if err := v(*listenData); err != nil {
			return err
		}
	}

	return nil
}

func (h *Hooks) executeOnPreStartupMessageHooks(data *PreStartupMessageData) error {
	for _, handler := range h.onPreStartup {
		if err := handler(data); err != nil {
			return err
		}
	}

	return nil
}

func (h *Hooks) executeOnPostStartupMessageHooks(data *PostStartupMessageData) error {
	for _, handler := range h.onPostStartup {
		if err := handler(data); err != nil {
			return err
		}
	}

	return nil
}

// snapshotOnPreShutdown copies the registered pre-shutdown hooks under the app
// mutex, so a hook may register others without deadlocking on the iteration.
func (h *Hooks) snapshotOnPreShutdown() []OnPreShutdownHandler {
	if h.app == nil {
		return h.onPreShutdown
	}
	h.app.mutex.Lock()
	defer h.app.mutex.Unlock()

	return append([]OnPreShutdownHandler(nil), h.onPreShutdown...)
}

// snapshotOnPostShutdown copies the registered post-shutdown hooks under the
// app mutex, for the same reason as snapshotOnPreShutdown.
func (h *Hooks) snapshotOnPostShutdown() []OnPostShutdownHandler {
	if h.app == nil {
		return h.onPostShutdown
	}
	h.app.mutex.Lock()
	defer h.app.mutex.Unlock()

	return append([]OnPostShutdownHandler(nil), h.onPostShutdown...)
}

func (h *Hooks) executeOnPreShutdownHooks() {
	// Snapshot under the app mutex the registration appends under: shutdown no
	// longer holds it while draining, so iterating the slice directly races.
	for _, v := range h.snapshotOnPreShutdown() {
		if err := v(); err != nil {
			log.Errorf("failed to call pre shutdown hook: %v", err)
		}
	}
}

func (h *Hooks) executeOnPostShutdownHooks(err error) {
	for _, v := range h.snapshotOnPostShutdown() {
		if hookErr := v(err); hookErr != nil {
			log.Errorf("failed to call post shutdown hook: %v", hookErr)
		}
	}
}

func (h *Hooks) executeOnForkHooks(pid int) {
	for _, v := range h.onFork {
		if err := v(pid); err != nil {
			log.Errorf("failed to call fork hook: %v", err)
		}
	}
}

func (h *Hooks) executeOnMountHooks(app *App) error {
	for _, v := range h.onMount {
		if err := v(app); err != nil {
			return err
		}
	}

	return nil
}
