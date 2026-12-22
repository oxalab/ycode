package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
)

type ExtensionUIContext struct {
	// Dialog signatures mirror the reference's ExtensionUIContext
	// (extensions/types.ts): title is the first parameter of every dialog.
	// Select returns the INDEX of the chosen option (-1 if cancelled) and
	// defaultIdx pre-selects an entry — a ycode extension on top of the
	// reference's shape (the reference's select has no default and resolves
	// the option string).
	Select  func(title string, options []string, defaultIdx int, timeoutMs int) (int, error)
	Confirm func(title string, message string, timeoutMs int) (bool, error)
	Input   func(title string, placeholder string, timeoutMs int) (string, error)
	// Editor swaps a multi-line editor into the prompt area and blocks until
	// the user submits (returns the text) or cancels (returns ""). prefill
	// pre-populates the editor. Interactive mode shows the ExtensionEditor
	// widget with Ctrl+G external-editor support; RPC mode forwards the
	// request to the host; print mode returns "".
	Editor func(title string, prefill string) (string, error)
	// Notify surfaces a message to the user. level is "info" | "warning" |
	// "error" (matching the reference's ctx.ui.notify). Interactive mode
	// appends a themed line to the chat transcript (info=dim, warning=warning-
	// colored "Warning: …", error=error-colored "Error: …"); RPC mode forwards
	// it to the host.
	Notify func(message, level string)
	// Status writes to the footer status bar. key namespaces the slot (the
	// reference keys a Map so concurrent extensions don't clobber each other);
	// empty message clears. Interactive mode currently keeps a single slot.
	Status func(key, message string)
}

var NoOpUIContext = ExtensionUIContext{
	Select:  func(title string, options []string, defaultIdx int, timeoutMs int) (int, error) { return -1, nil },
	Confirm: func(title, message string, timeoutMs int) (bool, error) { return false, nil },
	Input:   func(title, placeholder string, timeoutMs int) (string, error) { return "", nil },
	Editor:  func(title, prefill string) (string, error) { return "", nil },
	Notify:  func(message, level string) {},
	Status:  func(key, message string) {},
}

type NewSessionHandler func(options map[string]any) (map[string]bool, error)
type ForkHandler func(entryID string, options map[string]any) (map[string]bool, error)
type NavigateTreeHandler func(targetID string, options map[string]any) (map[string]bool, error)
type SwitchSessionHandler func(sessionPath string, options map[string]any) (map[string]bool, error)
type ReloadHandler func() error
type ShutdownHandler func()

type BeforeAgentStartCombinedResult struct {
	Messages     []any
	SystemPrompt *string
}

type ResourcesDiscoverPaths struct {
	SkillPaths  []PathWithExtension
	PromptPaths []PathWithExtension
	ThemePaths  []PathWithExtension
}

type PathWithExtension struct {
	Path          string
	ExtensionPath string
}

type ExtensionRunner struct {
	mu               sync.RWMutex
	extensions       []*Extension
	runtime          *ExtensionRuntime
	uiContext        ExtensionUIContext
	cwd              string
	sessionManager   any
	modelRegistry    any
	errorListeners   []ExtensionErrorListener
	errorListenersMu sync.RWMutex
	hasUI            bool

	getModel             func() any
	isIdleFn             func() bool
	getSignalFn          func() context.Context
	waitForIdleFn        func() error
	abortFn              func()
	hasPendingMessagesFn func() bool
	getContextUsageFn    func() *ContextUsage
	compactFn            func(options *CompactOptions) error
	getSystemPromptFn    func() string
	newSessionHandler    NewSessionHandler
	forkHandler          ForkHandler
	navigateTreeHandler  NavigateTreeHandler
	switchSessionHandler SwitchSessionHandler
	reloadHandler        ReloadHandler
	shutdownHandler      ShutdownHandler
	shortcutDiagnostics  []any
	commandDiagnostics   []any
	staleMessage         string
}

func NewExtensionRunner(
	extensions []*Extension,
	runtime *ExtensionRuntime,
	cwd string,
	sessionManager any,
	modelRegistry any,
) *ExtensionRunner {
	return &ExtensionRunner{
		extensions:           extensions,
		runtime:              runtime,
		uiContext:            NoOpUIContext,
		cwd:                  cwd,
		sessionManager:       sessionManager,
		modelRegistry:        modelRegistry,
		getModel:             func() any { return nil },
		isIdleFn:             func() bool { return true },
		getSignalFn:          func() context.Context { return nil },
		waitForIdleFn:        func() error { return nil },
		abortFn:              func() {},
		hasPendingMessagesFn: func() bool { return false },
		getContextUsageFn:    func() *ContextUsage { return nil },
		compactFn:            func(options *CompactOptions) error { return nil },
		getSystemPromptFn:    func() string { return "" },
		newSessionHandler:    func(options map[string]any) (map[string]bool, error) { return map[string]bool{"cancelled": false}, nil },
		forkHandler: func(entryID string, options map[string]any) (map[string]bool, error) {
			return map[string]bool{"cancelled": false}, nil
		},
		navigateTreeHandler: func(targetID string, options map[string]any) (map[string]bool, error) {
			return map[string]bool{"cancelled": false}, nil
		},
		switchSessionHandler: func(sessionPath string, options map[string]any) (map[string]bool, error) {
			return map[string]bool{"cancelled": false}, nil
		},
		reloadHandler:   func() error { return nil },
		shutdownHandler: func() {},
	}
}

func (r *ExtensionRunner) BindCore(
	actions *ExtensionActions,
	contextActions *ExtensionContextActions,
	providerActions *struct {
		RegisterProvider   func(name string, config *ProviderConfig)
		UnregisterProvider func(name string)
	},
) {
	if actions != nil {
		r.runtime.Actions = actions
	}
	if contextActions != nil {
		r.runtime.ContextActions = contextActions

		r.getModel = func() any {
			if contextActions.GetModel != nil {
				return contextActions.GetModel()
			}
			return nil
		}
		r.getSignalFn = func() context.Context {
			if contextActions.GetSignal != nil {
				return contextActions.GetSignal()
			}
			return nil
		}
		// Only override the constructor defaults when the caller actually provides
		// a callback. Without these guards, a contextActions with nil fields (e.g.
		// HasPendingMessages unset) clobbers the safe default with nil, and
		// CreateContext then panics calling it — which crashed SetModel →
		// SetThinkingLevel → Emit on any /model selection.
		if contextActions.IsIdle != nil {
			r.isIdleFn = contextActions.IsIdle
		}
		if contextActions.Abort != nil {
			r.abortFn = contextActions.Abort
		}
		if contextActions.HasPendingMessages != nil {
			r.hasPendingMessagesFn = contextActions.HasPendingMessages
		}
		if contextActions.Shutdown != nil {
			r.shutdownHandler = contextActions.Shutdown
		}
		if contextActions.GetContextUsage != nil {
			r.getContextUsageFn = contextActions.GetContextUsage
		}
		if contextActions.Compact != nil {
			r.compactFn = contextActions.Compact
		}
		if contextActions.GetSystemPrompt != nil {
			r.getSystemPromptFn = contextActions.GetSystemPrompt
		}
	}

	// Flush pending provider registrations
	for _, reg := range r.runtime.PendingProviderRegistrations {
		if providerActions != nil && providerActions.RegisterProvider != nil {
			providerActions.RegisterProvider(reg.Name, reg.Config)
		}
	}
	r.runtime.PendingProviderRegistrations = nil

	// Replace register/unregister with direct calls
	if providerActions != nil {
		r.runtime.RegisterProviderFn = func(name string, config *ProviderConfig, extensionPath string) {
			providerActions.RegisterProvider(name, config)
		}
		r.runtime.UnregisterProviderFn = func(name string) {
			providerActions.UnregisterProvider(name)
		}
	}
}

func (r *ExtensionRunner) BindCommandContext(actions *ExtensionCommandContextActions) {
	if actions != nil {
		r.waitForIdleFn = actions.WaitForIdle
		if actions.NewSession != nil {
			r.newSessionHandler = actions.NewSession
		}
		if actions.Fork != nil {
			r.forkHandler = actions.Fork
		}
		if actions.NavigateTree != nil {
			r.navigateTreeHandler = actions.NavigateTree
		}
		if actions.SwitchSession != nil {
			r.switchSessionHandler = actions.SwitchSession
		}
		if actions.Reload != nil {
			r.reloadHandler = actions.Reload
		}
	}
}

func (r *ExtensionRunner) SetUIContext(uiContext *ExtensionUIContext) {
	if uiContext != nil {
		r.uiContext = *uiContext
		r.hasUI = true
	} else {
		r.uiContext = NoOpUIContext
		r.hasUI = false
	}
}

func (r *ExtensionRunner) GetUIContext() ExtensionUIContext {
	return r.uiContext
}

func (r *ExtensionRunner) HasUI() bool {
	return r.hasUI
}

func (r *ExtensionRunner) GetExtensionPaths() []string {
	paths := make([]string, len(r.extensions))
	for i, ext := range r.extensions {
		paths[i] = ext.Path
	}
	return paths
}

func (r *ExtensionRunner) GetAllRegisteredTool() []*RegisteredTool {
	toolsByName := make(map[string]*RegisteredTool)
	for _, ext := range r.extensions {
		for name, tool := range ext.Tools {
			if _, exists := toolsByName[name]; !exists {
				toolsByName[name] = tool
			}
		}
	}
	result := make([]*RegisteredTool, 0, len(toolsByName))
	for _, tool := range toolsByName {
		result = append(result, tool)
	}
	return result
}

func (r *ExtensionRunner) GetFlags() map[string]*ExtensionFlag {
	allFlags := make(map[string]*ExtensionFlag)
	for _, ext := range r.extensions {
		for name, flag := range ext.Flags {
			if _, exists := allFlags[name]; !exists {
				allFlags[name] = flag
			}
		}
	}
	return allFlags
}
func (r *ExtensionRunner) SetFlagValue(name string, value any) {
	r.runtime.FlagValues[name] = value
}

func (r *ExtensionRunner) GetFlagValues() map[string]any {
	result := make(map[string]any, len(r.runtime.FlagValues))
	for k, v := range r.runtime.FlagValues {
		result[k] = v
	}
	return result
}

func (r *ExtensionRunner) GetShortcuts(resolvedKeybindings map[string]any) map[string]*ExtensionShortcut {
	r.shortcutDiagnostics = nil
	extensionShortcuts := make(map[string]*ExtensionShortcut)

	for _, ext := range r.extensions {
		for key, shortcut := range ext.Shortcuts {
			normalizedKey := strings.ToLower(key)
			if _, exists := extensionShortcuts[normalizedKey]; !exists {
				extensionShortcuts[normalizedKey] = shortcut
			}
		}
	}
	return extensionShortcuts
}

func (r *ExtensionRunner) GetShortcutDiagnostics() []any {
	return r.shortcutDiagnostics
}

func (r *ExtensionRunner) Invalidate(message string) {
	if message == "" {
		message = "This extension ctx is stale after session replacement or reload."
	}
	r.mu.Lock()
	first := r.staleMessage == ""
	if first {
		r.staleMessage = message
	}
	r.mu.Unlock()
	if first {
		r.runtime.Invalidate(message)
	}
}

// IsStale reports whether the runner was invalidated. Every Emit method panics
// from then on.
func (r *ExtensionRunner) IsStale() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.staleMessage != ""
}

// IgnoreStale runs fn and swallows the panic an invalidated runner raises. For
// work that can still be in flight when its session is replaced.
func (r *ExtensionRunner) IgnoreStale(fn func()) {
	defer func() {
		if p := recover(); p != nil && !r.IsStale() {
			panic(p)
		}
	}()
	fn()
}

func (r *ExtensionRunner) assertActive() {
	r.mu.RLock()
	message := r.staleMessage
	r.mu.RUnlock()
	if message != "" {
		panic(message)
	}
}

func (r *ExtensionRunner) OnError(listener ExtensionErrorListener) {
	r.errorListenersMu.Lock()
	r.errorListeners = append(r.errorListeners, listener)
	r.errorListenersMu.Unlock()
}

func (r *ExtensionRunner) EmitError(err ExtensionError) {
	r.errorListenersMu.RLock()
	listeners := make([]ExtensionErrorListener, len(r.errorListeners))
	copy(listeners, r.errorListeners)
	r.errorListenersMu.RUnlock()

	for _, listener := range listeners {
		listener(err)
	}
}

func (r *ExtensionRunner) HasHandlers(eventType string) bool {
	for _, ext := range r.extensions {
		if handlers, ok := ext.Handlers[eventType]; ok && len(handlers) > 0 {
			return true
		}
	}
	return false
}

func (r *ExtensionRunner) GetMessageRenderer(customType string) MessageRenderer {
	for _, ext := range r.extensions {
		if renderer, ok := ext.MessageRenderers[customType]; ok {
			return renderer
		}
	}
	return nil
}

func (r *ExtensionRunner) GetRegisteredCommands() []*ResolvedCommand {
	r.commandDiagnostics = nil
	return r.resolveRegisteredCommands()
}

func (r *ExtensionRunner) GetCommandDiagnostics() []any {
	return r.commandDiagnostics
}

func (r *ExtensionRunner) GetCommand(name string) *ResolvedCommand {
	commands := r.resolveRegisteredCommands()
	for _, cmd := range commands {
		if cmd.InvocationName == name {
			return cmd
		}
	}
	return nil
}

func (r *ExtensionRunner) resolveRegisteredCommands() []*ResolvedCommand {
	var commands []*RegisteredCommand
	counts := make(map[string]int)

	for _, ext := range r.extensions {
		for _, cmd := range ext.Commands {
			commands = append(commands, cmd)
			counts[cmd.Name]++
		}
	}

	seen := make(map[string]int)
	takenNames := make(map[string]bool)
	result := make([]*ResolvedCommand, len(commands))

	for i, cmd := range commands {
		occurrence := seen[cmd.Name] + 1
		seen[cmd.Name] = occurrence

		invocationName := cmd.Name
		if counts[cmd.Name] > 1 {
			invocationName = fmt.Sprintf("%s:%d", cmd.Name, occurrence)
		}

		for takenNames[invocationName] {
			occurrence++
			invocationName = fmt.Sprintf("%s:%d", cmd.Name, occurrence)
		}
		takenNames[invocationName] = true

		result[i] = &ResolvedCommand{
			RegisteredCommand: *cmd,
			InvocationName:    invocationName,
		}
	}

	return result
}

func (r *ExtensionRunner) Shutdown() {
	r.shutdownHandler()
}

func (r *ExtensionRunner) CreateContext() map[string]any {
	r.assertActive()
	ctx := make(map[string]any)
	// POINTER, not value: BuildJSContext reads runnerCtx["ui"].(*ExtensionUIContext)
	// — a struct value never matched, so ctx.ui was undefined for EVERY real
	// session handler (events/tools/commands — the E1 live-binary finding; the
	// in-process ui tests pass because they hand-build the ctx map with a
	// pointer). Copy: ExtensionUIContext is a struct of func fields.
	ui := r.uiContext
	ctx["ui"] = &ui
	ctx["hasUI"] = r.HasUI()
	ctx["cwd"] = r.cwd
	ctx["sessionManager"] = r.sessionManager
	ctx["modelRegistry"] = r.modelRegistry
	ctx["model"] = r.getModel()
	ctx["isIdle"] = r.isIdleFn()
	ctx["signal"] = r.getSignalFn()
	ctx["abort"] = r.abortFn
	ctx["hasPendingMessages"] = r.hasPendingMessagesFn()
	ctx["shutdown"] = r.shutdownHandler
	ctx["getContextUsage"] = r.getContextUsageFn
	ctx["compact"] = r.compactFn
	ctx["getSystemPrompt"] = r.getSystemPromptFn
	return ctx
}

func (r *ExtensionRunner) CreateCommandContext() map[string]any {
	ctx := r.CreateContext()
	ctx["waitForIdle"] = r.waitForIdleFn
	ctx["newSession"] = r.newSessionHandler
	ctx["fork"] = r.forkHandler
	ctx["navigateTree"] = r.navigateTreeHandler
	ctx["switchSession"] = r.switchSessionHandler
	ctx["reload"] = r.reloadHandler
	return ctx
}

// sessionBeforeEvents are the events whose handler RESULTS carry meaning
// beyond cancel (TS runner.ts:671 isSessionBeforeEvent): the last non-empty
// handler result is returned to the caller, cancel short-circuits.
var sessionBeforeEvents = map[string]bool{
	"session_before_switch":  true,
	"session_before_fork":    true,
	"session_before_compact": true,
	"session_before_tree":    true,
}

// handlerResult reads what an event handler returned: *T from a Go handler, or
// a JS object (already decoded to map[string]any) converted through T's json
// tags. nil for no result; anything that is not an object counts as none, like
// the reference's property reads on it.
func handlerResult[T any](result any) (*T, error) {
	switch v := result.(type) {
	case *T:
		return v, nil
	case T:
		return &v, nil
	case map[string]any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("handler result: %w", err)
		}
		out := new(T)
		if err := json.Unmarshal(b, out); err != nil {
			return nil, fmt.Errorf("handler result: %w", err)
		}
		return out, nil
	}
	return nil, nil
}

// messageRole reads the role of a message in either form (typed or decoded JS).
// Tool results are "tool" here and "toolResult" in pi; both names mean the same.
func messageRole(msg any) string {
	var probe struct {
		Role string `json:"role"`
	}
	switch m := msg.(type) {
	case interface{ Role() string }: // the app's own messages
		probe.Role = m.Role()
	default:
		if b, err := json.Marshal(msg); err == nil {
			_ = json.Unmarshal(b, &probe)
		}
	}
	if probe.Role == "toolResult" {
		return "tool"
	}
	return probe.Role
}

func (r *ExtensionRunner) Emit(ctx context.Context, event any) (any, error) {
	extCtx := r.CreateContext()

	eventMap, ok := event.(map[string]any)
	if !ok {
		return nil, nil
	}
	eventType, _ := eventMap["type"].(string)

	// TS runner.ts:680-712: for session_before_* events the last non-empty
	// handler result is captured and returned (cancel short-circuits) — a
	// handler may supply e.g. {compaction: {...}} for session_before_compact.
	var captured map[string]any

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers[eventType]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			result, err := handler(event, extCtx)
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, eventType, err))
				continue
			}

			if result != nil {
				resultMap, _ := result.(map[string]any)
				if cancelled, _ := resultMap["cancel"].(bool); cancelled {
					return result, nil
				}
				if sessionBeforeEvents[eventType] && resultMap != nil {
					captured = resultMap
				}
			}
		}
	}

	if captured != nil {
		return captured, nil
	}
	return nil, nil
}

// EmitMessageEnd returns the replacement message, or nil when no handler made
// one. Each handler sees the previous one's replacement; one with another role
// is refused.
func (r *ExtensionRunner) EmitMessageEnd(ctx context.Context, event *MessageEndEvent) (any, error) {
	extCtx := r.CreateContext()
	currentMessage := event.Message
	modified := false

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["message_end"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			result, err := handler(&MessageEndEvent{Type: event.Type, Message: currentMessage}, extCtx)
			var res *MessageEndEventResult
			if err == nil {
				res, err = handlerResult[MessageEndEventResult](result)
			}
			if err == nil && res != nil && res.Message != nil && messageRole(res.Message) != messageRole(currentMessage) {
				err = errors.New("message_end handlers must return a message with the same role")
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "message_end", err))
				continue
			}
			if res != nil && res.Message != nil {
				currentMessage = res.Message
				modified = true
			}
		}
	}

	if modified {
		return currentMessage, nil
	}
	return nil, nil
}

// EmitToolResult runs the tool_result handlers. Each sees the changes of those
// before it; the result carries only the parts some handler changed (nil when
// none did).
func (r *ExtensionRunner) EmitToolResult(ctx context.Context, event *ToolResultEvent) (*ToolResultEventResult, error) {
	extCtx := r.CreateContext()
	currentEvent := *event
	currentEvent.Input = event.Args
	if currentEvent.Details == nil {
		currentEvent.Details = event.Result
	}
	var changed ToolResultEventResult

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["tool_result"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			handlerEvent := currentEvent
			result, err := handler(&handlerEvent, extCtx)
			var res *ToolResultEventResult
			if err == nil {
				res, err = handlerResult[ToolResultEventResult](result)
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "tool_result", err))
				continue
			}
			if res == nil {
				continue
			}
			if res.Content != nil {
				currentEvent.Content, changed.Content = res.Content, res.Content
			}
			if res.Details != nil {
				currentEvent.Details, currentEvent.Result, changed.Details = res.Details, res.Details, res.Details
			}
			if res.IsError != nil {
				currentEvent.IsError, changed.IsError = *res.IsError, res.IsError
			}
		}
	}

	if changed.Content == nil && changed.Details == nil && changed.IsError == nil {
		return nil, nil
	}
	return &changed, nil
}

// EmitToolCall asks the tool_call handlers whether a call may run. The first
// one to block wins. A handler that fails is reported and also returned as the
// error, which the caller treats as a block: a permission gate that broke must
// not let the call through.
func (r *ExtensionRunner) EmitToolCall(ctx context.Context, event *ToolCallEvent) (*ToolCallEventResult, error) {
	extCtx := r.CreateContext()
	withInput := *event
	withInput.Input = event.Args
	event = &withInput

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["tool_call"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			result, err := handler(event, extCtx)
			var res *ToolCallEventResult
			if err == nil {
				res, err = handlerResult[ToolCallEventResult](result)
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "tool_call", err))
				return nil, err
			}
			if res != nil && res.Block {
				return res, nil
			}
		}
	}

	return nil, nil
}

func (r *ExtensionRunner) EmitUserBash(ctx context.Context, event *UserBashEvent) (*UserBashEventResult, error) {
	extCtx := r.CreateContext()

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["user_bash"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			result, err := handler(event, extCtx)
			var res *UserBashEventResult
			if err == nil {
				res, err = handlerResult[UserBashEventResult](result)
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "user_bash", err))
				continue
			}
			if res != nil {
				return res, nil
			}
		}
	}

	return nil, nil
}

func (r *ExtensionRunner) EmitContext(ctx context.Context, messages []any) ([]any, error) {
	extCtx := r.CreateContext()
	currentMessages := make([]any, len(messages))
	copy(currentMessages, messages)

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["context"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			event := &ContextEvent{Type: "context", Messages: currentMessages}
			result, err := handler(event, extCtx)
			var res *ContextEventResult
			if err == nil {
				res, err = handlerResult[ContextEventResult](result)
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "context", err))
				continue
			}
			if res != nil && res.Messages != nil {
				currentMessages = res.Messages
			}
		}
	}

	return currentMessages, nil
}

func (r *ExtensionRunner) EmitBeforeProviderRequest(ctx context.Context, payload any) (any, error) {
	extCtx := r.CreateContext()
	currentPayload := payload

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["before_provider_request"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			event := &BeforeProviderRequestEvent{Type: "before_provider_request", Payload: currentPayload}
			result, err := handler(event, extCtx)
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "before_provider_request", err))
				continue
			}

			if result != nil {
				currentPayload = result
			}
		}
	}

	return currentPayload, nil
}

func (r *ExtensionRunner) EmitBeforeAgentStart(
	ctx context.Context,
	prompt string,
	images []any,
	systemPrompt string,
	systemPromptOptions any,
) (*BeforeAgentStartCombinedResult, error) {
	extCtx := r.CreateContext()
	currentSystemPrompt := systemPrompt
	var messages []any
	systemPromptModified := false

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["before_agent_start"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			event := &BeforeAgentStartEvent{
				Type:                "before_agent_start",
				Prompt:              prompt,
				Images:              images,
				SystemPrompt:        currentSystemPrompt,
				SystemPromptOptions: systemPromptOptions,
			}
			result, err := handler(event, extCtx)
			var res *BeforeAgentStartEventResult
			if err == nil {
				res, err = handlerResult[BeforeAgentStartEventResult](result)
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "before_agent_start", err))
				continue
			}
			if res == nil {
				continue
			}
			if res.Message != nil {
				messages = append(messages, res.Message)
			}
			if res.SystemPrompt != nil {
				currentSystemPrompt = *res.SystemPrompt
				systemPromptModified = true
			}
		}
	}

	if len(messages) == 0 && !systemPromptModified {
		return nil, nil
	}
	combined := &BeforeAgentStartCombinedResult{Messages: messages}
	if systemPromptModified {
		combined.SystemPrompt = &currentSystemPrompt
	}
	return combined, nil
}

func (r *ExtensionRunner) EmitResourcesDiscover(ctx context.Context, cwd, reason string) *ResourcesDiscoverPaths {
	extCtx := r.CreateContext()
	result := &ResourcesDiscoverPaths{}

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["resources_discover"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			event := &ResourcesDiscoverEvent{Type: "resources_discover", Cwd: cwd, Reason: reason}
			handlerReturn, err := handler(event, extCtx)
			var discoverResult *ResourcesDiscoverResult
			if err == nil {
				discoverResult, err = handlerResult[ResourcesDiscoverResult](handlerReturn)
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "resources_discover", err))
				continue
			}

			if discoverResult != nil {
				for _, p := range discoverResult.SkillPaths {
					result.SkillPaths = append(result.SkillPaths, PathWithExtension{Path: p, ExtensionPath: ext.Path})
				}
				for _, p := range discoverResult.PromptPaths {
					result.PromptPaths = append(result.PromptPaths, PathWithExtension{Path: p, ExtensionPath: ext.Path})
				}
				for _, p := range discoverResult.ThemePaths {
					result.ThemePaths = append(result.ThemePaths, PathWithExtension{Path: p, ExtensionPath: ext.Path})
				}
			}
		}
	}

	return result
}

func (r *ExtensionRunner) EmitInput(ctx context.Context, text string, images []any, source InputSource) *InputEventResult {
	extCtx := r.CreateContext()
	currentText := text
	var currentImages []any
	if images != nil {
		currentImages = make([]any, len(images))
		copy(currentImages, images)
	}

	for _, ext := range r.extensions {
		handlers, ok := ext.Handlers["input"]
		if !ok || len(handlers) == 0 {
			continue
		}

		for _, handler := range handlers {
			event := &InputEvent{Type: "input", Text: currentText, Images: currentImages, Source: source, PiSource: source}
			result, err := handler(event, extCtx)
			var res *InputEventResult
			if err == nil {
				res, err = handlerResult[InputEventResult](result)
			}
			if err != nil {
				r.EmitError(newExtensionError(ext.Path, "input", err))
				continue
			}
			if res == nil {
				continue
			}
			if res.Action == "handled" {
				return res
			}
			if res.Action == "transform" {
				currentText = res.Text
				if res.Images != nil {
					currentImages = res.Images
				}
			}
		}
	}

	if currentText != text || !equalImages(currentImages, images) {
		return &InputEventResult{Action: "transform", Text: currentText, Images: currentImages}
	}
	return &InputEventResult{Action: "continue"}
}

func equalImages(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		// DeepEqual: an image may arrive as a map, which == panics on.
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func EmitSessionShutdownEvent(runner *ExtensionRunner, event *SessionShutdownEvent) (bool, error) {
	if runner.HasHandlers("session_shutdown") {
		_, err := runner.Emit(context.TODO(), event)
		return err == nil, err
	}
	return false, nil
}
