package sdk

import (
	"context"
	"fmt"
	"sync"
	"time"

	"ycode/packages/llm/src"
)

func defaultConvertToLlm(messages []AgentMessage) ([]llm.Message, error) {
	var result []llm.Message
	for _, msg := range messages {
		switch m := msg.(type) {
		case llm.UserMessage:
			result = append(result, m)
		case llm.AssistantMessage:
			result = append(result, m)
		case llm.ToolResultMessage[any]:
			result = append(result, m)
		}
	}
	return result, nil
}

var defaultModel = llm.Model[llm.Api]{
	ID:            "unknown",
	Name:          "unknown",
	Api:           "unknown",
	Provider:      "unknown",
	BaseURL:       "unknown",
	Reasoning:     false,
	Input:         []llm.InputType{},
	Cost:          llm.ModelCost{},
	ContextWindow: 0,
	MaxTokens:     0,
}

var emptyUsage = llm.Usage{
	Input:       0,
	Output:      0,
	CacheRead:   0,
	CacheWrite:  0,
	TotalTokens: 0,
}

// --- Pending Message Queue ---
type PendingMessageQueue struct {
	// mu: Enqueue arrives from the RPC dispatcher goroutine while the agent
	// loop Drains — unsynchronized slice access raced (and could even lose an
	// append).
	mu       sync.Mutex
	messages []AgentMessage
	mode     QueueMode
}

func NewPendingMessageQueue(mode QueueMode) *PendingMessageQueue {
	return &PendingMessageQueue{
		messages: []AgentMessage{},
		mode:     mode,
	}
}

func (q *PendingMessageQueue) Enqueue(message AgentMessage) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.messages = append(q.messages, message)
}

func (q *PendingMessageQueue) HasItems() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.messages) > 0
}

// Len returns the number of queued messages (get_state.pendingMessageCount).
func (q *PendingMessageQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.messages)
}

// Clear empties the queue. (The body was historically empty — every Clear
// caller, including Agent.Reset, silently kept its queued messages.)
func (q *PendingMessageQueue) Clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.messages = []AgentMessage{}
}

func (q *PendingMessageQueue) Drain() []AgentMessage {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.mode == QueueModeAll {
		drained := make([]AgentMessage, len(q.messages))
		copy(drained, q.messages)
		q.messages = []AgentMessage{}
		return drained
	}

	if len(q.messages) == 0 {
		return []AgentMessage{}
	}
	first := q.messages[0]
	q.messages = q.messages[1:]
	return []AgentMessage{first}
}

// --- activeRun ---
type activeRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	// ctx is this run's abort context (TS agent.signal); read by Signal().
	ctx context.Context
}

// --- AgentOptions ---
type AgentOptions struct {
	InititalState    *PartialAgentState
	ConvertToLlm     func(messages []AgentMessage) ([]llm.Message, error)
	TransformContext func(messages []AgentMessage, signal context.Context) ([]AgentMessage, error)
	StreamFn         StreamFn
	GetApiKey        func(provider string) (string, error)
	OnResponse       func(response *llm.StreamOptions)
	BeforeToolCall   func(ctx BeforeToolCallContext, signal context.Context) (*BeforeToolCallResult, error)
	AfterToolCall    func(ctx AfterToolCallContext, signal context.Context) (*AfterToolCallResult, error)
	SteeringMode     QueueMode
	FollowUpMode     QueueMode
	SessionID        string
	ThinkingBudgets  *llm.ThinkingBudgets
	Transport        llm.Transport
	MaxRetryDelayMs  int
	ToolExecution    ToolExecutionMode
}

type PartialAgentState struct {
	SystemPrompt  string
	Model         *llm.Model[llm.Api]
	ThinkingLevel ThinkingLevel
	Tools         []AgentTool[any]
	Messages      []AgentMessage
}

// --- Agent ---

type Agent struct {
	mu sync.RWMutex

	// Mutable state (Alterable State)
	systemPrompt     string
	model            llm.Model[llm.Api]
	thinkingLevel    ThinkingLevel
	tools            []AgentTool[any]
	messages         []AgentMessage
	isStreaming      bool
	streamingMessage AgentMessage
	pendingToolCalls map[string]bool
	errorMessage     string

	// Callbacks
	convertToLlm     func(messages []AgentMessage) ([]llm.Message, error)
	transformContext func(messages []AgentMessage, signal context.Context) ([]AgentMessage, error)
	streamFn         StreamFn
	getApiKey        func(provider string) (string, error)
	onResponse       func(response *llm.StreamOptions)
	beforeToolCall   func(ctx BeforeToolCallContext, signal context.Context) (*BeforeToolCallResult, error)
	afterToolCall    func(ctx AfterToolCallContext, signal context.Context) (*AfterToolCallResult, error)
	onMessageEnd     func(message AgentMessage, signal context.Context) AgentMessage

	// Session config
	sessionID       string
	thinkingBudgets *llm.ThinkingBudgets
	transport       llm.Transport
	maxRetryDelayMs int
	toolExecution   ToolExecutionMode

	// Queues
	steeringQueue *PendingMessageQueue
	followUpQueue *PendingMessageQueue

	// Listeners
	listeners []func(event AgentEvent, signal context.Context) error

	// Active run
	run *activeRun
}

func NewAgent(options AgentOptions) *Agent {
	model := defaultModel
	if options.InititalState != nil && options.InititalState.Model != nil {
		model = *options.InititalState.Model
	}

	thinkingLevel := ThinkingOff
	if options.InititalState != nil && options.InititalState.ThinkingLevel != "" {
		thinkingLevel = options.InititalState.ThinkingLevel
	}

	var tools []AgentTool[any]
	if options.InititalState != nil && options.InititalState.Tools != nil {
		tools = make([]AgentTool[any], len(options.InititalState.Tools))
		copy(tools, options.InititalState.Tools)
	}

	var messages []AgentMessage
	if options.InititalState != nil && options.InititalState.Messages != nil {
		messages = make([]AgentMessage, len(options.InititalState.Messages))
		copy(messages, options.InititalState.Messages)
	}

	convertToLlm := options.ConvertToLlm
	if convertToLlm == nil {
		convertToLlm = defaultConvertToLlm
	}

	steeringMode := options.SteeringMode
	if steeringMode == "" {
		steeringMode = QueueModeOneAtATime
	}

	followUpMode := options.FollowUpMode
	if followUpMode == "" {
		followUpMode = QueueModeOneAtATime
	}

	transport := options.Transport
	if transport == "" {
		// TS settings-manager.ts:659 defaults the transport setting to "auto"
		// — codex tries the WebSocket transport first and falls back to SSE.
		transport = llm.TransportAuto
	}

	toolExecution := options.ToolExecution
	if toolExecution == "" {
		toolExecution = ToolExecutionParallel
	}

	return &Agent{
		systemPrompt: func() string {
			if options.InititalState != nil {
				return options.InititalState.SystemPrompt
			}
			return ""
		}(),
		model:            model,
		thinkingLevel:    thinkingLevel,
		tools:            tools,
		messages:         messages,
		isStreaming:      false,
		pendingToolCalls: make(map[string]bool),

		convertToLlm:     convertToLlm,
		transformContext: options.TransformContext,
		streamFn:         options.StreamFn,
		getApiKey:        options.GetApiKey,
		onResponse:       options.OnResponse,
		beforeToolCall:   options.BeforeToolCall,
		afterToolCall:    options.AfterToolCall,

		sessionID:       options.SessionID,
		thinkingBudgets: options.ThinkingBudgets,
		transport:       transport,
		maxRetryDelayMs: options.MaxRetryDelayMs,
		toolExecution:   toolExecution,

		steeringQueue: NewPendingMessageQueue(steeringMode),
		followUpQueue: NewPendingMessageQueue(followUpMode),
		listeners:     []func(event AgentEvent, signal context.Context) error{},
	}
}

// --- Subscribe ---

func (a *Agent) Subscribe(listener func(event AgentEvent, signal context.Context) error) func() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.listeners = append(a.listeners, listener)
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		for i, l := range a.listeners {
			if &l == &listener {
				a.listeners = append(a.listeners[:i], a.listeners[i+1:]...)
				break
			}
		}
	}
}

// --- State Getters ---
func (a *Agent) SystemPrompt() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.systemPrompt
}

func (a *Agent) Model() llm.Model[llm.Api] {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.model
}

func (a *Agent) ThinkingLevel() ThinkingLevel {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.thinkingLevel
}

func (a *Agent) Tools() []AgentTool[any] {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.tools
}

func (a *Agent) Messages() []AgentMessage {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.messages
}

func (a *Agent) IsStreaming() bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.isStreaming
}

// Signal returns the active run's abort context, or nil when idle — the
// counterpart of the reference's agent.signal (extensions bind it as
// ctx.getSignal). Cancelled by Abort.
func (a *Agent) Signal() context.Context {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.run == nil {
		return nil
	}
	return a.run.ctx
}

func (a *Agent) IsStreamingMessage() AgentMessage {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.streamingMessage
}

func (a *Agent) PendingToolCalls() map[string]bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.pendingToolCalls
}

func (a *Agent) ErrorMessage() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.errorMessage
}

// --- State Setters ---
func (a *Agent) SetSystemPrompt(prompt string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.systemPrompt = prompt
}

func (a *Agent) SetModel(model llm.Model[llm.Api]) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = model
}

func (a *Agent) SetThinkingLevel(level ThinkingLevel) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.thinkingLevel = level
}

func (a *Agent) SetTools(tools []AgentTool[any]) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tools = make([]AgentTool[any], len(tools))
	copy(a.tools, tools)
}

func (a *Agent) SetMessages(messages []AgentMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.messages = make([]AgentMessage, len(messages))
	copy(a.messages, messages)
}

// SetBeforeToolCall installs a hook invoked by the loop before each tool call.
// Pass nil to disable. The hook may return Block=true to prevent execution
// (the loop emits an error tool result in its place). Mirrors the TS
// `agent.beforeToolCall = ...` assignment.
func (a *Agent) SetBeforeToolCall(fn func(ctx BeforeToolCallContext, signal context.Context) (*BeforeToolCallResult, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.beforeToolCall = fn
}

// SetAfterToolCall installs a hook invoked by the loop after each tool call.
// Pass nil to disable. The hook may override Content/Details/IsError/Terminate
// on the finalized result. Mirrors the TS `agent.afterToolCall = ...` assignment.
func (a *Agent) SetAfterToolCall(fn func(ctx AfterToolCallContext, signal context.Context) (*AfterToolCallResult, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.afterToolCall = fn
}

// SetOnMessageEnd installs a hook that may replace each finished message before
// its message_end event goes out (see AgentLoopConfig.OnMessageEnd). Pass nil to
// disable. The reference lets a message_end listener mutate the message object
// in place; Go messages are values, so the replacement is returned instead.
func (a *Agent) SetOnMessageEnd(fn func(message AgentMessage, signal context.Context) AgentMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onMessageEnd = fn
}

// --- Queue Mode ---
func (a *Agent) SetSteeringMode(mode QueueMode) {
	a.steeringQueue.mode = mode
}

func (a *Agent) SteeringMode() QueueMode {
	return a.steeringQueue.mode
}

func (a *Agent) SetFollowUpMode(mode QueueMode) {
	a.followUpQueue.mode = mode
}

func (a *Agent) FollowUpMode() QueueMode {
	return a.followUpQueue.mode
}

// --- Queue Operations ---

// SteeringQueueLen returns the number of queued steering messages.
func (a *Agent) SteeringQueueLen() int {
	return a.steeringQueue.Len()
}

// FollowUpQueueLen returns the number of queued follow-up messages.
func (a *Agent) FollowUpQueueLen() int {
	return a.followUpQueue.Len()
}

func (a *Agent) Steer(message AgentMessage) {
	a.steeringQueue.Enqueue(message)
}

func (a *Agent) FollowUp(message AgentMessage) {
	a.followUpQueue.Enqueue(message)
}

func (a *Agent) ClearSteeringQueue() {
	a.steeringQueue.Clear()
}

func (a *Agent) ClearFollowUpQueue() {
	a.followUpQueue.Clear()
}

func (a *Agent) ClearAllQueues() {
	a.ClearSteeringQueue()
	a.ClearFollowUpQueue()
}

func (a *Agent) HasQueuedMessages() bool {
	return a.steeringQueue.HasItems() || a.followUpQueue.HasItems()
}

// --- Abort / Wait --
func (a *Agent) Abort() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run != nil {
		a.run.cancel()
	}
}

func (a *Agent) WaitForIdle() {
	a.mu.RLock()
	run := a.run
	a.mu.RUnlock()
	if run != nil {
		<-run.done
	}
}

// --- Reset ---
func (a *Agent) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.messages = []AgentMessage{}
	a.isStreaming = false
	a.streamingMessage = nil
	a.pendingToolCalls = make(map[string]bool)
	a.errorMessage = ""
	a.followUpQueue.Clear()
	a.steeringQueue.Clear()
}

// --- Prompt ---
func (a *Agent) Prompt(ctx context.Context, input interface{}, images ...llm.ImageContent) error {
	a.mu.Lock()
	if a.run != nil {
		a.mu.Unlock()
		return fmt.Errorf("agent is already processing a prompt. Use Steer() or FollowUp() to queue messages, or wait for comppletion")
	}
	a.mu.Unlock()

	messages := a.normalizePromptInput(input, images)
	return a.runPromptMessages(ctx, messages)
}

// --- Continue ---

func (a *Agent) Continue(ctx context.Context) error {
	a.mu.Lock()
	if a.run != nil {
		a.mu.Unlock()
		return fmt.Errorf("agent is already processing. Wait for completion before continuing")
	}
	a.mu.Unlock()

	a.mu.RLock()
	lastIdx := len(a.messages) - 1
	a.mu.RUnlock()

	if lastIdx < 0 {
		return fmt.Errorf("no messages to continue from")
	}
	a.mu.RLock()
	lastMessage := a.messages[lastIdx]
	a.mu.RUnlock()

	if msg, ok := lastMessage.(llm.AssistantMessage); ok && msg.Role == llm.RoleAssistant {
		queuedSteering := a.steeringQueue.Drain()
		if len(queuedSteering) > 0 {
			return a.runPromptMessagesSkipSteering(ctx, queuedSteering)
		}
		queuedFollowUps := a.followUpQueue.Drain()
		if len(queuedFollowUps) > 0 {
			return a.runPromptMessages(ctx, queuedFollowUps)
		}
		return fmt.Errorf("cannot continue from message role: assistant")
	}
	return a.runContinuation(ctx)
}

// --- Private Helpers ---

func (a *Agent) normalizePromptInput(input interface{}, images []llm.ImageContent) []AgentMessage {
	switch v := input.(type) {
	case []AgentMessage:
		return v
	case AgentMessage:
		return []AgentMessage{v}
	case string:
		content := []llm.ContentBlock{llm.TextContent{Type: "text", Text: v}}
		for _, img := range images {
			content = append(content, img)
		}
		return []AgentMessage{llm.UserMessage{
			Role:      llm.RoleUser,
			Content:   content,
			Timestamp: time.Now().UnixMilli(),
		}}
	default:
		return []AgentMessage{}
	}
}

func (a *Agent) createContextSnapshot() AgentContext {
	a.mu.RLock()
	defer a.mu.RUnlock()

	return AgentContext{
		SystemPrompt: a.systemPrompt,
		Messages:     append([]AgentMessage{}, a.messages...),
		Tools:        append([]AgentTool[any]{}, a.tools...),
	}
}

func (a *Agent) createLoopConfig(skipInitialSteeringPoll bool) AgentLoopConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()

	return AgentLoopConfig{
		Model:           a.model,
		Reasoning:       a.thinkingLevel,
		SessionID:       a.sessionID,
		ThinkingBudget:  a.thinkingBudgets,
		Transport:       a.transport,
		MaxRetryDelayMs: a.maxRetryDelayMs,
		ToolExecution:   a.toolExecution,

		ConvertToLlm:     a.convertToLlm,
		TransformContext: a.transformContext,
		GetApiKey:        a.getApiKey,
		OnResponse:       a.onResponse,
		BeforeToolCall:   a.beforeToolCall,
		AfterToolCall:    a.afterToolCall,
		OnMessageEnd:     a.onMessageEnd,

		GetSteeringMessages: func() ([]AgentMessage, error) {
			if skipInitialSteeringPoll {
				skipInitialSteeringPoll = false
				return []AgentMessage{}, nil
			}
			return a.steeringQueue.Drain(), nil
		},
		GetFollowUpMessages: func() ([]AgentMessage, error) {
			return a.followUpQueue.Drain(), nil
		},
	}
}

func (a *Agent) runPromptMessages(ctx context.Context, messages []AgentMessage) error {
	return a.runWithLifecycle(ctx, func(runCtx context.Context) error {
		_, err := RunAgentLoop(
			messages,
			a.createContextSnapshot(),
			// false: the entry steering poll RUNS on prompt runs — TS passes
			// skipInitialSteeringPoll only on the Continue path (agent.ts:347),
			// where it drains the queue itself. With `true` here, a steer queued
			// before the prompt (e.g. one that survived an abort) was delivered
			// one LLM round late, after the prompt's own response.
			a.createLoopConfig(false),
			func(event AgentEvent) error {
				return a.processEvents(event, runCtx)
			},
			runCtx,
			a.streamFn,
		)
		return err
	})
}

func (a *Agent) runPromptMessagesSkipSteering(ctx context.Context, messages []AgentMessage) error {
	return a.runWithLifecycle(ctx, func(runCtx context.Context) error {
		_, err := RunAgentLoop(
			messages,
			a.createContextSnapshot(),
			a.createLoopConfig(true),
			func(event AgentEvent) error {
				return a.processEvents(event, runCtx)
			},
			runCtx,
			a.streamFn,
		)
		return err
	})
}

func (a *Agent) runContinuation(ctx context.Context) error {
	return a.runWithLifecycle(ctx, func(runCtx context.Context) error {
		_, err := RunAgentLoopContinue(
			a.createContextSnapshot(),
			a.createLoopConfig(false),
			func(event AgentEvent) error {
				return a.processEvents(event, runCtx)
			},
			runCtx,
			a.streamFn,
		)
		return err
	})
}

func (a *Agent) runWithLifecycle(parentCtx context.Context, executor func(ctx context.Context) error) error {
	a.mu.Lock()
	if a.run != nil {
		a.mu.Unlock()
		return fmt.Errorf("agent is already processing")
	}

	ctx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	a.run = &activeRun{cancel: cancel, done: done, ctx: ctx}
	a.isStreaming = true
	a.streamingMessage = nil
	a.errorMessage = ""
	a.mu.Unlock() // release before the (potentially long) streaming executor below

	var runErr error
	func() {
		defer func() {
			a.mu.Lock()
			a.isStreaming = false
			a.streamingMessage = nil
			a.pendingToolCalls = make(map[string]bool)
			a.run = nil
			close(done)
			a.mu.Unlock()
		}()
		runErr = executor(ctx)
		if runErr != nil {
			a.handleRunFailure(runErr, ctx.Err() != nil)
		}
	}()
	return runErr
}

func (a *Agent) handleRunFailure(err error, aborted bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	stopReason := llm.StopReasonError
	if aborted {
		stopReason = llm.StopReasonAborted
	}

	errMsg := err.Error()
	failureMessage := llm.AssistantMessage{
		Role:         llm.RoleAssistant,
		Content:      []llm.ContentBlock{llm.TextContent{Type: "text", Text: ""}},
		Api:          a.model.Api,
		Provider:     a.model.Provider,
		Model:        a.model.ID,
		Usage:        emptyUsage,
		StopReason:   stopReason,
		ErrorMessage: errMsg,
		Timestamp:    time.Now().UnixMilli(),
	}
	a.messages = append(a.messages, failureMessage)
	a.errorMessage = errMsg
}

func (a *Agent) processEvents(event AgentEvent, signal context.Context) error {
	a.mu.Lock()
	switch e := event.(type) {
	case EventMessageStart:
		a.streamingMessage = e.Message
	case EventMessageUpdate:
		a.streamingMessage = e.Message
	case EventMessageEnd:
		a.streamingMessage = nil
		a.messages = append(a.messages, e.Message)
	case EventToolExecutionStart:
		a.pendingToolCalls[e.ToolCallID] = true
	case EventToolExecutionEnd:
		delete(a.pendingToolCalls, e.ToolCallID)
	case EventTurnEnd:
		if msg, ok := e.Message.(llm.AssistantMessage); ok && msg.ErrorMessage != "" {
			a.errorMessage = msg.ErrorMessage
		}
	case EventAgentEnd:
		a.streamingMessage = nil
	}
	a.mu.Unlock()

	// Notify Listeners
	a.mu.RLock()
	listeners := make([]func(event AgentEvent, signal context.Context) error, len(a.listeners))
	copy(listeners, a.listeners)
	a.mu.RUnlock()

	for _, listener := range listeners {
		if err := listener(event, signal); err != nil {
			return err
		}
	}
	return nil
}
