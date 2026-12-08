package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	cavosmath "github.com/cavos-io/rtp-agent/library/math"
)

type ChatContextDictOptions struct {
	IncludeImage        bool
	IncludeAudio        bool
	IncludeTimestamp    bool
	IncludeOptionalNull bool
	ExcludeFunctionCall bool
	ExcludeMetrics      bool
	ExcludeConfigUpdate bool
}

type ChatContextProviderFormatOptions struct {
	InjectDummyUserMessage    *bool
	InjectTrailingUserMessage *bool
	ThoughtSignatures         map[string][]byte
}

func (o ChatContextProviderFormatOptions) injectDummyUserMessage() bool {
	if o.InjectDummyUserMessage == nil {
		return true
	}
	return *o.InjectDummyUserMessage
}

func (o ChatContextProviderFormatOptions) injectTrailingUserMessage() bool {
	if o.InjectTrailingUserMessage == nil {
		return false
	}
	return *o.InjectTrailingUserMessage
}

type ChatMessageArgs struct {
	ID          string
	Role        ChatRole
	Content     []ChatContent
	Text        string
	Interrupted bool
	CreatedAt   time.Time
	Extra       map[string]any
	Metrics     map[string]any
}

type ChatContextCopyOptions struct {
	ExcludeFunctionCall bool
	ExcludeInstructions bool
	ExcludeEmptyMessage bool
	ExcludeHandoff      bool
	ExcludeConfigUpdate bool

	ExcludeTranscriptOnly bool
	Tools                 []interface{}
}

type ChatContextUpsertOptions struct {
	AllowTypeMismatch bool
}

func (c *ChatContext) Copy(options ...ChatContextCopyOptions) *ChatContext {
	var opts ChatContextCopyOptions
	if len(options) > 0 {
		opts = options[0]
	}

	newCtx := EmptyChatContext()
	validTools := make(map[string]struct{})
	for _, name := range c.GetToolNames(opts.Tools) {
		validTools[name] = struct{}{}
	}
	filterByTools := opts.Tools != nil
	for _, item := range c.Items {
		if opts.ExcludeFunctionCall && isFunctionChatItem(item) {
			continue
		}
		if opts.ExcludeInstructions && isInstructionMessage(item) {
			continue
		}
		if opts.ExcludeEmptyMessage && isEmptyMessage(item) {
			continue
		}
		if opts.ExcludeHandoff && item.GetType() == "agent_handoff" {
			continue
		}
		if opts.ExcludeConfigUpdate && item.GetType() == "agent_config_update" {
			continue
		}
		if opts.ExcludeTranscriptOnly {
			if msg, ok := item.(*ChatMessage); ok && msg.TranscriptOnly {
				continue
			}
		}
		if filterByTools && isFunctionChatItem(item) {
			if _, ok := validTools[functionChatItemName(item)]; !ok {
				continue
			}
		}
		newCtx.Items = append(newCtx.Items, item)
	}
	return newCtx
}

func (c *ChatContext) ReadOnly() *ChatContext {
	if c == nil {
		return (&ChatContext{}).ReadOnly()
	}
	view := c.Copy()
	view.readOnly = true
	return view
}

func (c *ChatContext) Readonly() bool {
	return c != nil && c.readOnly
}

func (c *ChatContext) ensureMutable() {
	if c != nil && c.readOnly {
		panic("trying to modify a read-only chat context, please use .copy() and agent.update_chat_ctx() to modify the chat context")
	}
}

func (c *ChatContext) AddMessage(args ChatMessageArgs) *ChatMessage {
	c.ensureMutable()
	createdAt := args.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	content := args.Content
	if content == nil {
		content = []ChatContent{{Text: args.Text}}
	}
	message := &ChatMessage{
		ID:          itemIDOrDefault(args.ID),
		Role:        args.Role,
		Content:     content,
		Interrupted: args.Interrupted,
		Extra:       args.Extra,
		Metrics:     args.Metrics,
		CreatedAt:   createdAt,
	}
	if args.CreatedAt.IsZero() {
		c.Append(message)
		return message
	}
	c.Insert(message)
	return message
}

func (c *ChatContext) Insert(items ...ChatItem) {
	c.ensureMutable()
	for _, item := range items {
		ensureChatItemDefaults(item)
		idx := c.FindInsertionIndex(item.GetCreatedAt())
		c.Items = append(c.Items[:idx], append([]ChatItem{item}, c.Items[idx:]...)...)
	}
}

func ensureChatItemDefaults(item ChatItem) {
	now := time.Now()
	switch it := item.(type) {
	case *ChatMessage:
		it.ID = itemIDOrDefault(it.ID)
		if it.CreatedAt.IsZero() {
			it.CreatedAt = now
		}
		if it.Extra == nil {
			it.Extra = make(map[string]any)
		}
		if it.Metrics == nil {
			it.Metrics = make(map[string]any)
		}
	case *FunctionCall:
		it.ID = itemIDOrDefault(it.ID)
		if it.CreatedAt.IsZero() {
			it.CreatedAt = now
		}
		if it.Extra == nil {
			it.Extra = make(map[string]any)
		}
	case *FunctionCallOutput:
		it.ID = itemIDOrDefault(it.ID)
		if it.CreatedAt.IsZero() {
			it.CreatedAt = now
		}
	case *AgentHandoff:
		it.ID = itemIDOrDefault(it.ID)
		if it.CreatedAt.IsZero() {
			it.CreatedAt = now
		}
	case *AgentConfigUpdate:
		it.ID = itemIDOrDefault(it.ID)
		if it.CreatedAt.IsZero() {
			it.CreatedAt = now
		}
	}
}

func (c *ChatContext) GetByID(itemID string) ChatItem {
	for _, item := range c.Items {
		if item.GetID() == itemID {
			return item
		}
	}
	return nil
}

func (c *ChatContext) IndexByID(itemID string) *int {
	for i, item := range c.Items {
		if item.GetID() == itemID {
			return &i
		}
	}
	return nil
}

func (c *ChatContext) UpsertItem(item ChatItem, options ...ChatContextUpsertOptions) error {
	c.ensureMutable()
	ensureChatItemDefaults(item)
	var opts ChatContextUpsertOptions
	if len(options) > 0 {
		opts = options[0]
	}

	idx := c.IndexByID(item.GetID())
	if idx == nil {
		c.Items = append(c.Items, item)
		return nil
	}
	if !opts.AllowTypeMismatch && item.GetType() != c.Items[*idx].GetType() {
		return fmt.Errorf("%s type mismatch: %s != %s", "Item", item.GetType(), c.Items[*idx].GetType())
	}
	c.Items[*idx] = item
	return nil
}

func (c *ChatContext) GetToolNames(tools []interface{}) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		switch t := tool.(type) {
		case string:
			names = append(names, t)
		case Toolset:
			names = append(names, c.GetToolNames(toolsAsInterfaces(t.Tools()))...)
		case Tool:
			names = append(names, t.Name())
		}
	}
	return names
}

func toolsAsInterfaces(tools []Tool) []interface{} {
	values := make([]interface{}, 0, len(tools))
	for _, tool := range tools {
		values = append(values, tool)
	}
	return values
}

func isFunctionChatItem(item ChatItem) bool {
	return item.GetType() == "function_call" || item.GetType() == "function_call_output"
}

func isInstructionMessage(item ChatItem) bool {
	msg, ok := item.(*ChatMessage)
	return ok && (msg.Role == ChatRoleSystem || msg.Role == ChatRoleDeveloper)
}

func isEmptyMessage(item ChatItem) bool {
	msg, ok := item.(*ChatMessage)
	return ok && len(msg.Content) == 0
}

func functionChatItemName(item ChatItem) string {
	switch it := item.(type) {
	case *FunctionCall:
		return it.Name
	case *FunctionCallOutput:
		return it.Name
	default:
		return ""
	}
}

func (c *ChatContext) Messages() []*ChatMessage {
	msgs := make([]*ChatMessage, 0)
	for _, item := range c.Items {
		if msg, ok := item.(*ChatMessage); ok {
			msgs = append(msgs, msg)
		}
	}
	return msgs
}

func (c *ChatContext) Truncate(maxItems int) *ChatContext {
	c.ensureMutable()
	if len(c.Items) <= maxItems {
		return c
	}

	var instructions ChatItem
	for _, item := range c.Items {
		if msg, ok := item.(*ChatMessage); ok && (msg.Role == ChatRoleSystem || msg.Role == ChatRoleDeveloper) {
			instructions = item
			break
		}
	}

	start := len(c.Items) - maxItems
	if maxItems == 0 {
		start = 0
	} else if maxItems < 0 {
		start = -maxItems
	}
	if start > len(c.Items) {
		start = len(c.Items)
	}
	newItems := c.Items[start:]

	// Don't start with function calls to avoid partial sequences.
	for len(newItems) > 0 && isFunctionChatItem(newItems[0]) {
		newItems = newItems[1:]
	}

	if instructions != nil {
		found := false
		for _, item := range newItems {
			if item.GetID() == instructions.GetID() {
				found = true
				break
			}
		}
		if !found {
			newItems = append([]ChatItem{instructions}, newItems...)
		}
	}

	c.Items = newItems
	return c
}

type ChatContextMergeOptions struct {
	ExcludeFunctionCall bool
	ExcludeInstructions bool
	ExcludeConfigUpdate bool
}

type ChatContextSummarizeOptions struct {
	KeepLastTurns int
}

func (c *ChatContext) Merge(other *ChatContext, options ...ChatContextMergeOptions) *ChatContext {
	c.ensureMutable()
	var opts ChatContextMergeOptions
	if len(options) > 0 {
		opts = options[0]
	}

	existingIDs := make(map[string]struct{})
	for _, item := range c.Items {
		existingIDs[item.GetID()] = struct{}{}
	}

	for _, item := range other.Items {
		if opts.ExcludeFunctionCall && isFunctionChatItem(item) {
			continue
		}
		if opts.ExcludeInstructions && isInstructionMessage(item) {
			continue
		}
		if opts.ExcludeConfigUpdate && item.GetType() == "agent_config_update" {
			continue
		}
		if _, ok := existingIDs[item.GetID()]; !ok {
			idx := c.FindInsertionIndex(item.GetCreatedAt())
			c.Items = append(c.Items[:idx], append([]ChatItem{item}, c.Items[idx:]...)...)
			existingIDs[item.GetID()] = struct{}{}
		}
	}
	return c
}

func (c *ChatContext) Summarize(ctx context.Context, llm LLM, options ...ChatContextSummarizeOptions) (*ChatContext, error) {
	c.ensureMutable()
	keepLastTurns := 2
	if len(options) > 0 {
		keepLastTurns = options[0].KeepLastTurns
	}

	splitIdx := len(c.Items)
	msgBudget := keepLastTurns * 2
	if msgBudget > 0 {
		msgCount := 0
		for i := len(c.Items) - 1; i >= 0; i-- {
			msg, ok := c.Items[i].(*ChatMessage)
			if !ok || (msg.Role != ChatRoleUser && msg.Role != ChatRoleAssistant) {
				continue
			}
			msgCount++
			if msgCount >= msgBudget {
				splitIdx = i
				break
			}
		}
		if msgCount < msgBudget {
			return c, nil
		}
	}
	if splitIdx == 0 {
		return c, nil
	}

	headItems := c.Items[:splitIdx]
	tailItems := append([]ChatItem(nil), c.Items[splitIdx:]...)
	toSummarize := make([]ChatItem, 0, len(headItems))
	for _, item := range headItems {
		switch it := item.(type) {
		case *ChatMessage:
			if it.Role != ChatRoleUser && it.Role != ChatRoleAssistant {
				continue
			}
			if isSummary, _ := it.Extra["is_summary"].(bool); isSummary {
				continue
			}
			if strings.TrimSpace(it.TextContent()) != "" {
				toSummarize = append(toSummarize, it)
			}
		case *FunctionCall, *FunctionCallOutput:
			toSummarize = append(toSummarize, item)
		}
	}
	if len(toSummarize) == 0 {
		return c, nil
	}

	contents := make([]string, 0, len(toSummarize))
	for _, item := range toSummarize {
		if msg := FunctionCallItemToMessage(item); msg != nil {
			contents = append(contents, msg.TextContent())
			continue
		}
		msg, ok := item.(*ChatMessage)
		if !ok {
			continue
		}
		contents = append(contents, ToXML(string(msg.Role), strings.TrimSpace(msg.TextContent()), nil))
	}
	sourceText := strings.TrimSpace(strings.Join(contents, "\n"))
	if sourceText == "" {
		return c, nil
	}

	summaryCtx := NewChatContext()
	summaryCtx.AddMessage(ChatMessageArgs{
		Role: ChatRoleSystem,
		Text: chatContextSummaryInstructions,
	})
	summaryCtx.AddMessage(ChatMessageArgs{
		Role: ChatRoleUser,
		Text: "Conversation to summarize:\n\n" + sourceText,
	})

	stream, err := llm.Chat(ctx, summaryCtx)
	if err != nil {
		return nil, err
	}
	response, err := CollectStream(stream)
	if err != nil {
		return nil, err
	}
	summary := strings.TrimSpace(response.Text)
	if summary == "" {
		return c, nil
	}

	preserved := make([]ChatItem, 0, len(headItems)+1+len(tailItems))
	for _, item := range headItems {
		switch it := item.(type) {
		case *ChatMessage:
			if it.Role == ChatRoleUser || it.Role == ChatRoleAssistant {
				continue
			}
		case *FunctionCall, *FunctionCallOutput:
			continue
		}
		preserved = append(preserved, item)
	}
	c.Items = preserved

	createdAt := time.Time{}
	if len(tailItems) > 0 {
		createdAt = tailItems[0].GetCreatedAt().Add(-time.Microsecond)
	} else if len(headItems) > 0 {
		createdAt = headItems[len(headItems)-1].GetCreatedAt().Add(time.Microsecond)
	}
	c.AddMessage(ChatMessageArgs{
		Role:      ChatRoleAssistant,
		Text:      ToXML("chat_history_summary", summary, nil),
		CreatedAt: createdAt,
		Extra:     map[string]any{"is_summary": true},
	})
	c.Items = append(c.Items, tailItems...)
	return c, nil
}

const chatContextSummaryInstructions = `Compress older conversation history into a short, faithful summary.

The conversation is formatted as XML. Here is how to read it:
- <user>...</user> - something the user said.
- <assistant>...</assistant> - something the assistant said.
- <function_call name="..." call_id="...">...</function_call> - the assistant invoked an action.
- <function_call_output name="..." call_id="...">...</function_call_output> - the result of that action. May contain <error>...</error> if it failed.

Guidelines:
- Distill the information learned from function call outputs into the summary. Do not mention that a tool/function was called - just preserve the knowledge gained.
- Focus on: user goals, constraints, decisions, key facts, preferences, entities, and any pending or unresolved tasks.
- Omit greetings, filler, and chit-chat.
- Be concise.`

func (c *ChatContext) IsEquivalent(other *ChatContext) bool {
	if c == other {
		return true
	}
	if other == nil || len(c.Items) != len(other.Items) {
		return false
	}

	for i, item := range c.Items {
		otherItem := other.Items[i]
		if item.GetID() != otherItem.GetID() || item.GetType() != otherItem.GetType() {
			return false
		}

		switch a := item.(type) {
		case *ChatMessage:
			b, ok := otherItem.(*ChatMessage)
			if !ok || a.Role != b.Role || a.Interrupted != b.Interrupted || !reflect.DeepEqual(a.Content, b.Content) {
				return false
			}
		case *FunctionCall:
			b, ok := otherItem.(*FunctionCall)
			if !ok || a.Name != b.Name || a.CallID != b.CallID || a.Arguments != b.Arguments {
				return false
			}
		case *FunctionCallOutput:
			b, ok := otherItem.(*FunctionCallOutput)
			if !ok || a.Name != b.Name || a.CallID != b.CallID || a.Output != b.Output || a.IsError != b.IsError {
				return false
			}
		}
	}

	return true
}

func ToXML(tagName string, content string, attrs map[string]any) string {
	attrsStr := xmlAttrsString(attrs)
	return toXMLWithAttrs(tagName, content, attrsStr)
}

func toXMLWithAttrs(tagName string, content string, attrsStr string) string {
	openTag := tagName
	if attrsStr != "" {
		openTag += " " + attrsStr
	}
	if content == "" {
		return fmt.Sprintf("<%s />", openTag)
	}
	return fmt.Sprintf("<%s>\n%s\n</%s>", openTag, content, tagName)
}

func xmlAttrsString(attrs map[string]any) string {
	if len(attrs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(attrs))
	for key := range attrs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf(`%s="%v"`, key, attrs[key]))
	}
	return strings.Join(parts, " ")
}

func xmlOrderedAttrsString(attrs ...xmlAttr) string {
	parts := make([]string, 0, len(attrs))
	for _, attr := range attrs {
		parts = append(parts, fmt.Sprintf(`%s="%v"`, attr.Key, attr.Value))
	}
	return strings.Join(parts, " ")
}

type xmlAttr struct {
	Key   string
	Value any
}

func FunctionCallItemToMessage(item ChatItem) *ChatMessage {
	switch it := item.(type) {
	case *FunctionCall:
		return &ChatMessage{
			Role: ChatRoleUser,
			Content: []ChatContent{{Text: toXMLWithAttrs("function_call", it.Arguments, xmlOrderedAttrsString(
				xmlAttr{Key: "name", Value: it.Name},
				xmlAttr{Key: "call_id", Value: it.CallID},
			))}},
			CreatedAt: it.CreatedAt,
			Extra:     map[string]any{"is_function_call": true},
		}
	case *FunctionCallOutput:
		output := it.Output
		if it.IsError {
			output = ToXML("error", it.Output, nil)
		}
		return &ChatMessage{
			Role: ChatRoleAssistant,
			Content: []ChatContent{{Text: toXMLWithAttrs("function_call_output", output, xmlOrderedAttrsString(
				xmlAttr{Key: "call_id", Value: it.CallID},
				xmlAttr{Key: "name", Value: it.Name},
			))}},
			CreatedAt: it.CreatedAt,
			Extra:     map[string]any{"is_function_call_output": true},
		}
	default:
		return nil
	}
}

func (c *ChatContext) ToDict(options ...ChatContextDictOptions) map[string]any {
	var opts ChatContextDictOptions
	if len(options) > 0 {
		opts = options[0]
	}

	items := make([]map[string]any, 0, len(c.Items))
	for _, item := range c.Items {
		if opts.ExcludeFunctionCall && isFunctionChatItem(item) {
			continue
		}
		if opts.ExcludeConfigUpdate && item.GetType() == "agent_config_update" {
			continue
		}
		if serialized := chatItemToDict(item, opts); serialized != nil {
			items = append(items, serialized)
		}
	}

	return map[string]any{"items": items}
}

func (c *ChatContext) MarshalJSON() ([]byte, error) {
	return json.Marshal(c.ToDict(ChatContextDictOptions{
		IncludeImage:     true,
		IncludeAudio:     true,
		IncludeTimestamp: true,
	}))
}

func (m *ChatMessage) MarshalJSON() ([]byte, error) {
	if m == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(chatItemToDict(m, ChatContextDictOptions{
		IncludeImage:        true,
		IncludeAudio:        true,
		IncludeTimestamp:    true,
		IncludeOptionalNull: true,
	}))
}

func (f *FunctionCall) MarshalJSON() ([]byte, error) {
	if f == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(chatItemToDict(f, ChatContextDictOptions{IncludeTimestamp: true, IncludeOptionalNull: true}))
}

func (f *FunctionCallOutput) MarshalJSON() ([]byte, error) {
	if f == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(chatItemToDict(f, ChatContextDictOptions{IncludeTimestamp: true, IncludeOptionalNull: true}))
}

func (a *AgentHandoff) MarshalJSON() ([]byte, error) {
	if a == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(chatItemToDict(a, ChatContextDictOptions{IncludeTimestamp: true, IncludeOptionalNull: true}))
}

func (a *AgentConfigUpdate) MarshalJSON() ([]byte, error) {
	if a == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(chatItemToDict(a, ChatContextDictOptions{IncludeTimestamp: true, IncludeOptionalNull: true}))
}

func (i *ImageContent) MarshalJSON() ([]byte, error) {
	if i == nil {
		return json.Marshal(nil)
	}
	i.ID = imageIDOrDefault(i.ID)
	data := map[string]any{
		"id":               i.ID,
		"type":             "image_content",
		"image":            i.Image,
		"inference_width":  nil,
		"inference_height": nil,
		"inference_detail": imageInferenceDetailOrDefault(i.InferenceDetail),
		"mime_type":        nil,
	}
	if i.InferenceWidth != nil {
		data["inference_width"] = *i.InferenceWidth
	}
	if i.InferenceHeight != nil {
		data["inference_height"] = *i.InferenceHeight
	}
	if i.MimeType != "" {
		data["mime_type"] = i.MimeType
	}
	return json.Marshal(data)
}

func (a *AudioContent) MarshalJSON() ([]byte, error) {
	if a == nil {
		return json.Marshal(nil)
	}
	data := map[string]any{
		"type":       "audio_content",
		"frame":      a.Frames,
		"transcript": nil,
	}
	if a.Transcript != "" {
		data["transcript"] = a.Transcript
	}
	return json.Marshal(data)
}

func (i *Instructions) MarshalJSON() ([]byte, error) {
	if i == nil {
		return json.Marshal(nil)
	}
	return json.Marshal(instructionsToDict(i))
}

func ChatContextFromDict(data map[string]any) (*ChatContext, error) {
	ctx := NewChatContext()
	if err := ctx.FromDict(data); err != nil {
		return nil, err
	}
	return ctx, nil
}

func (c *ChatContext) FromDict(data map[string]any) error {
	items, ok := data["items"]
	if !ok {
		return fmt.Errorf("items is required")
	}
	if items == nil {
		return fmt.Errorf("items must be a list")
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(encoded, c); err != nil {
		return err
	}
	return nil
}

func (c *ChatContext) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Items *[]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.Items == nil {
		return fmt.Errorf("items is required")
	}

	items := make([]ChatItem, 0, len(*decoded.Items))
	for _, rawItem := range *decoded.Items {
		item, err := chatItemFromJSON(rawItem)
		if err != nil {
			return err
		}
		items = append(items, item)
	}

	c.Items = items
	return nil
}

func chatItemFromJSON(data []byte) (ChatItem, error) {
	var discriminator struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &discriminator); err != nil {
		return nil, err
	}

	switch discriminator.Type {
	case "message":
		return chatMessageFromJSON(data)
	case "function_call":
		var item struct {
			ID        string         `json:"id"`
			CallID    *string        `json:"call_id"`
			Name      *string        `json:"name"`
			Arguments *string        `json:"arguments"`
			Extra     map[string]any `json:"extra"`
			GroupID   *string        `json:"group_id"`
			CreatedAt *float64       `json:"created_at"`
		}
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		if item.CallID == nil {
			return nil, fmt.Errorf("function_call call_id is required")
		}
		if item.Name == nil {
			return nil, fmt.Errorf("function_call name is required")
		}
		if item.Arguments == nil {
			return nil, fmt.Errorf("function_call arguments is required")
		}
		return &FunctionCall{
			ID:        itemIDOrDefault(item.ID),
			CallID:    *item.CallID,
			Name:      *item.Name,
			Arguments: *item.Arguments,
			Extra:     nonNilMap(item.Extra),
			GroupID:   item.GroupID,
			CreatedAt: chatItemCreatedAtOrDefault(item.CreatedAt),
		}, nil
	case "function_call_output":
		var item struct {
			ID            string   `json:"id"`
			CallID        *string  `json:"call_id"`
			Name          string   `json:"name"`
			Output        *string  `json:"output"`
			IsError       *bool    `json:"is_error"`
			ReplyRequired *bool    `json:"reply_required"`
			CreatedAt     *float64 `json:"created_at"`
		}
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		if item.CallID == nil {
			return nil, fmt.Errorf("function_call_output call_id is required")
		}
		if item.Output == nil {
			return nil, fmt.Errorf("function_call_output output is required")
		}
		if item.IsError == nil {
			return nil, fmt.Errorf("function_call_output is_error is required")
		}
		return &FunctionCallOutput{
			ID:            itemIDOrDefault(item.ID),
			CallID:        *item.CallID,
			Name:          item.Name,
			Output:        *item.Output,
			IsError:       *item.IsError,
			SuppressReply: item.ReplyRequired != nil && !*item.ReplyRequired,
			CreatedAt:     chatItemCreatedAtOrDefault(item.CreatedAt),
		}, nil
	case "agent_handoff":
		var item struct {
			ID         string   `json:"id"`
			OldAgentID *string  `json:"old_agent_id"`
			NewAgentID *string  `json:"new_agent_id"`
			CreatedAt  *float64 `json:"created_at"`
		}
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		if item.NewAgentID == nil {
			return nil, fmt.Errorf("agent_handoff new_agent_id is required")
		}
		return &AgentHandoff{
			ID:         itemIDOrDefault(item.ID),
			OldAgentID: item.OldAgentID,
			NewAgentID: *item.NewAgentID,
			CreatedAt:  chatItemCreatedAtOrDefault(item.CreatedAt),
		}, nil
	case "agent_config_update":
		var item struct {
			ID           string          `json:"id"`
			Instructions json.RawMessage `json:"instructions"`
			ToolsAdded   []string        `json:"tools_added"`
			ToolsRemoved []string        `json:"tools_removed"`
			CreatedAt    *float64        `json:"created_at"`
		}
		if err := json.Unmarshal(data, &item); err != nil {
			return nil, err
		}
		instructions, variants, err := agentConfigInstructionsFromJSON(item.Instructions)
		if err != nil {
			return nil, err
		}
		return &AgentConfigUpdate{
			ID:                  itemIDOrDefault(item.ID),
			Instructions:        instructions,
			InstructionVariants: variants,
			ToolsAdded:          item.ToolsAdded,
			ToolsRemoved:        item.ToolsRemoved,
			CreatedAt:           chatItemCreatedAtOrDefault(item.CreatedAt),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported chat item type %q", discriminator.Type)
	}
}

func agentConfigInstructionsFromJSON(data json.RawMessage) (*string, *Instructions, error) {
	if len(data) == 0 || string(data) == "null" {
		return nil, nil, nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		return &text, nil, nil
	}
	content, err := chatContentFromJSON(data)
	if err != nil {
		return nil, nil, err
	}
	if content.Instructions == nil {
		return nil, nil, fmt.Errorf("agent_config_update instructions must be a string or instructions object")
	}
	text = content.Instructions.String()
	return &text, content.Instructions, nil
}

func chatMessageFromJSON(data []byte) (*ChatMessage, error) {
	var item struct {
		ID                   string             `json:"id"`
		Role                 *ChatRole          `json:"role"`
		Content              *[]json.RawMessage `json:"content"`
		Interrupted          bool               `json:"interrupted"`
		TranscriptConfidence *float64           `json:"transcript_confidence"`
		Extra                map[string]any     `json:"extra"`
		Metrics              map[string]any     `json:"metrics"`
		CreatedAt            *float64           `json:"created_at"`
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return nil, err
	}
	if item.Role == nil {
		return nil, fmt.Errorf("message role is required")
	}
	if *item.Role != ChatRoleDeveloper && *item.Role != ChatRoleSystem && *item.Role != ChatRoleUser && *item.Role != ChatRoleAssistant {
		return nil, fmt.Errorf("unsupported message role %q", *item.Role)
	}
	if item.Content == nil {
		return nil, fmt.Errorf("message content is required")
	}

	content := make([]ChatContent, 0, len(*item.Content))
	for _, rawContent := range *item.Content {
		parsed, err := chatContentFromJSON(rawContent)
		if err != nil {
			return nil, err
		}
		content = append(content, parsed)
	}

	return &ChatMessage{
		ID:                   itemIDOrDefault(item.ID),
		Role:                 *item.Role,
		Content:              content,
		Interrupted:          item.Interrupted,
		TranscriptConfidence: item.TranscriptConfidence,
		Extra:                nonNilMap(item.Extra),
		Metrics:              nonNilMap(item.Metrics),
		CreatedAt:            chatItemCreatedAtOrDefault(item.CreatedAt),
	}, nil
}

func chatContentFromJSON(data []byte) (ChatContent, error) {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		return ChatContent{Text: text}, nil
	}

	var discriminator struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &discriminator); err != nil {
		return ChatContent{}, err
	}

	switch discriminator.Type {
	case "instructions":
		var instructions struct {
			Audio *string `json:"audio"`
			Text  *string `json:"text"`
		}
		if err := json.Unmarshal(data, &instructions); err != nil {
			return ChatContent{}, err
		}
		if instructions.Audio == nil {
			return ChatContent{}, fmt.Errorf("instructions audio is required")
		}
		if instructions.Text == nil {
			return ChatContent{Instructions: NewInstructions(*instructions.Audio)}, nil
		}
		return ChatContent{Instructions: NewInstructions(*instructions.Audio, *instructions.Text)}, nil
	case "image_content":
		var image struct {
			ID              string `json:"id"`
			Image           *any   `json:"image"`
			InferenceWidth  *int   `json:"inference_width"`
			InferenceHeight *int   `json:"inference_height"`
			InferenceDetail string `json:"inference_detail"`
			MimeType        string `json:"mime_type"`
		}
		if err := json.Unmarshal(data, &image); err != nil {
			return ChatContent{}, err
		}
		if image.Image == nil {
			return ChatContent{}, fmt.Errorf("image_content image is required")
		}
		return ChatContent{Image: &ImageContent{
			ID:              imageIDOrDefault(image.ID),
			Image:           *image.Image,
			InferenceWidth:  image.InferenceWidth,
			InferenceHeight: image.InferenceHeight,
			InferenceDetail: imageInferenceDetailOrDefault(image.InferenceDetail),
			MimeType:        image.MimeType,
		}}, nil
	case "audio_content":
		var audio struct {
			Frames     *[]any `json:"frame"`
			Transcript string `json:"transcript"`
		}
		if err := json.Unmarshal(data, &audio); err != nil {
			return ChatContent{}, err
		}
		if audio.Frames == nil {
			return ChatContent{}, fmt.Errorf("audio_content frame is required")
		}
		return ChatContent{Audio: &AudioContent{
			Frames:     *audio.Frames,
			Transcript: audio.Transcript,
		}}, nil
	default:
		return ChatContent{}, fmt.Errorf("unsupported chat content type %q", discriminator.Type)
	}
}

func chatItemToDict(item ChatItem, opts ChatContextDictOptions) map[string]any {
	switch it := item.(type) {
	case *ChatMessage:
		it.ID = itemIDOrDefault(it.ID)
		data := map[string]any{
			"id":          it.ID,
			"type":        "message",
			"role":        string(it.Role),
			"content":     chatContentToDict(it.Content, opts),
			"interrupted": it.Interrupted,
			"extra":       nonNilMap(it.Extra),
		}
		if !opts.ExcludeMetrics {
			data["metrics"] = nonNilMap(it.Metrics)
		}
		if it.TranscriptConfidence != nil {
			data["transcript_confidence"] = *it.TranscriptConfidence
		}
		addCreatedAt(data, it.CreatedAt, opts)
		return data
	case *FunctionCall:
		it.ID = itemIDOrDefault(it.ID)
		data := map[string]any{
			"id":        it.ID,
			"type":      "function_call",
			"call_id":   it.CallID,
			"arguments": it.Arguments,
			"name":      it.Name,
			"extra":     nonNilMap(it.Extra),
		}
		if it.GroupID != nil {
			data["group_id"] = *it.GroupID
		} else if opts.IncludeOptionalNull {
			data["group_id"] = nil
		}
		addCreatedAt(data, it.CreatedAt, opts)
		return data
	case *FunctionCallOutput:
		it.ID = itemIDOrDefault(it.ID)
		data := map[string]any{
			"id":       it.ID,
			"type":     "function_call_output",
			"name":     it.Name,
			"call_id":  it.CallID,
			"output":   it.Output,
			"is_error": it.IsError,
		}
		if it.SuppressReply {
			data["reply_required"] = false
		}
		addCreatedAt(data, it.CreatedAt, opts)
		return data
	case *AgentHandoff:
		it.ID = itemIDOrDefault(it.ID)
		data := map[string]any{
			"id":           it.ID,
			"type":         "agent_handoff",
			"new_agent_id": it.NewAgentID,
		}
		if it.OldAgentID != nil {
			data["old_agent_id"] = *it.OldAgentID
		} else if opts.IncludeOptionalNull {
			data["old_agent_id"] = nil
		}
		addCreatedAt(data, it.CreatedAt, opts)
		return data
	case *AgentConfigUpdate:
		it.ID = itemIDOrDefault(it.ID)
		data := map[string]any{
			"id":   it.ID,
			"type": "agent_config_update",
		}
		if it.InstructionVariants != nil {
			data["instructions"] = instructionsToDict(it.InstructionVariants)
		} else if it.Instructions != nil {
			data["instructions"] = *it.Instructions
		}
		if it.ToolsAdded != nil {
			data["tools_added"] = it.ToolsAdded
		}
		if it.ToolsRemoved != nil {
			data["tools_removed"] = it.ToolsRemoved
		}
		addCreatedAt(data, it.CreatedAt, opts)
		return data
	default:
		return nil
	}
}

func chatContentToDict(content []ChatContent, opts ChatContextDictOptions) []any {
	serialized := make([]any, 0, len(content))
	for _, item := range content {
		if item.Text != "" || (item.Instructions == nil && item.Image == nil && item.Audio == nil) {
			serialized = append(serialized, item.Text)
		}
		if item.Instructions != nil {
			serialized = append(serialized, instructionsToDict(item.Instructions))
		}
		if opts.IncludeImage && item.Image != nil {
			serialized = append(serialized, imageContentToDict(item.Image))
		}
		if opts.IncludeAudio && item.Audio != nil {
			serialized = append(serialized, audioContentToDict(item.Audio))
		}
	}
	return serialized
}

func chatContentText(item ChatContent) string {
	if item.Text != "" {
		return item.Text
	}
	if item.Instructions != nil {
		return item.Instructions.String()
	}
	return ""
}

func instructionsToDict(instructions *Instructions) map[string]any {
	data := map[string]any{
		"type":  "instructions",
		"audio": instructions.Audio,
	}
	if instructions.textSet {
		data["text"] = instructions.Text
	}
	return data
}

func imageContentToDict(image *ImageContent) map[string]any {
	image.ID = imageIDOrDefault(image.ID)
	data := map[string]any{
		"id":               image.ID,
		"type":             "image_content",
		"image":            image.Image,
		"inference_detail": imageInferenceDetailOrDefault(image.InferenceDetail),
	}
	if image.InferenceWidth != nil {
		data["inference_width"] = *image.InferenceWidth
	}
	if image.InferenceHeight != nil {
		data["inference_height"] = *image.InferenceHeight
	}
	if image.MimeType != "" {
		data["mime_type"] = image.MimeType
	}
	return data
}

func itemIDOrDefault(id string) string {
	if id == "" {
		return cavosmath.ShortUUID("item_")
	}
	return id
}

func imageIDOrDefault(id string) string {
	if id == "" {
		return cavosmath.ShortUUID("img_")
	}
	return id
}

func imageInferenceDetailOrDefault(detail string) string {
	if detail == "" {
		return "auto"
	}
	return detail
}

func audioContentToDict(audio *AudioContent) map[string]any {
	data := map[string]any{
		"type":  "audio_content",
		"frame": audio.Frames,
	}
	if audio.Transcript != "" {
		data["transcript"] = audio.Transcript
	}
	return data
}

func addCreatedAt(data map[string]any, createdAt time.Time, opts ChatContextDictOptions) {
	if opts.IncludeTimestamp {
		data["created_at"] = float64(createdAt.UnixNano()) / float64(time.Second)
	}
}

func unixSecondsToTime(seconds *float64) time.Time {
	if seconds == nil {
		return time.Time{}
	}
	nanos := int64(*seconds * float64(time.Second))
	return time.Unix(0, nanos)
}

func chatItemCreatedAtOrDefault(seconds *float64) time.Time {
	if seconds == nil {
		return time.Now()
	}
	return unixSecondsToTime(seconds)
}

func nonNilMap(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	return value
}

func (c *ChatContext) FindInsertionIndex(createdAt time.Time) int {
	for i := len(c.Items) - 1; i >= 0; i-- {
		if !c.Items[i].GetCreatedAt().After(createdAt) {
			return i + 1
		}
	}
	return 0
}

func (c *ChatContext) ToProviderFormat(format string, options ...ChatContextProviderFormatOptions) ([]map[string]any, any) {
	messages, extra, _ := c.ToProviderFormatE(format, options...)
	return messages, extra
}

func (c *ChatContext) ToProviderFormatE(format string, options ...ChatContextProviderFormatOptions) ([]map[string]any, any, error) {
	var opts ChatContextProviderFormatOptions
	if len(options) > 0 {
		opts = options[0]
	}

	if format == "openai" {
		messages := make([]map[string]any, 0)
		for _, group := range groupOpenAIToolCalls(c.Items) {
			if group.message == nil && len(group.toolCalls) == 0 && len(group.toolOutputs) == 0 {
				continue
			}

			var msg map[string]any
			if group.message != nil {
				var err error
				msg, err = openAIChatMessage(group.message)
				if err != nil {
					return nil, nil, err
				}
			} else {
				msg = map[string]any{"role": "assistant"}
			}

			if len(group.toolCalls) > 0 {
				toolCalls := make([]map[string]any, 0, len(group.toolCalls))
				for _, toolCall := range group.toolCalls {
					toolCalls = append(toolCalls, openAIToolCall(toolCall))
				}
				msg["tool_calls"] = toolCalls
			}
			messages = append(messages, msg)

			for _, toolOutput := range group.toolOutputs {
				messages = append(messages, openAIToolOutput(toolOutput))
			}
		}
		return messages, nil, nil
	}
	if format == "openai.responses" {
		items := make([]map[string]any, 0)
		for _, group := range groupOpenAIToolCalls(c.Items) {
			if group.message == nil && len(group.toolCalls) == 0 && len(group.toolOutputs) == 0 {
				continue
			}
			if group.message != nil {
				msg, err := openAIResponsesMessage(group.message)
				if err != nil {
					return nil, nil, err
				}
				items = append(items, msg)
			}
			for _, toolCall := range group.toolCalls {
				items = append(items, openAIResponsesToolCall(toolCall))
			}
			for _, toolOutput := range group.toolOutputs {
				items = append(items, openAIResponsesToolOutput(toolOutput))
			}
		}
		return items, nil, nil
	}
	if format == "google" {
		if err := validateProviderImages(c.Items); err != nil {
			return nil, nil, err
		}
		return c.toGoogleProviderFormat(opts)
	}
	if format == "anthropic" {
		if err := validateProviderImages(c.Items); err != nil {
			return nil, nil, err
		}
		return c.toAnthropicProviderFormat(opts)
	}
	if format == "aws" {
		if err := validateAWSProviderImages(c.Items); err != nil {
			return nil, nil, err
		}
		return c.toAWSProviderFormat(opts)
	}
	if format == "mistralai" {
		messages, extra, err := c.toMistralProviderFormat()
		if err != nil {
			return nil, nil, err
		}
		return messages, extra, nil
	}
	return nil, nil, fmt.Errorf("%s provider format: %s", "Unsupported", format)
}

func (c *ChatContext) toGoogleProviderFormat(opts ChatContextProviderFormatOptions) ([]map[string]any, any, error) {
	turns := make([]map[string]any, 0)
	systemMessages := make([]string, 0)
	currentRole := ""
	parts := make([]map[string]any, 0)
	items := inlineMidConversationInstructions(c.Items)

	flush := func() {
		if currentRole == "" || len(parts) == 0 {
			return
		}
		role := currentRole
		if role == "tool" {
			role = "user"
		}
		turns = append(turns, map[string]any{
			"role":  role,
			"parts": parts,
		})
		parts = make([]map[string]any, 0)
	}

	for _, group := range groupOpenAIToolCalls(items) {
		for _, item := range group.flatten() {
			if msg, ok := item.(*ChatMessage); ok && msg.Role == ChatRoleSystem && msg.TextContent() != "" {
				systemMessages = append(systemMessages, msg.TextContent())
				continue
			}

			role := googleItemRole(item)
			if role == "" {
				continue
			}
			if role != currentRole {
				flush()
				currentRole = role
			}
			itemParts, err := googleItemParts(item, opts)
			if err != nil {
				return nil, nil, err
			}
			parts = append(parts, itemParts...)
		}
	}
	flush()

	if opts.injectDummyUserMessage() && currentRole != "user" && currentRole != "tool" {
		turns = append(turns, map[string]any{
			"role":  "user",
			"parts": []map[string]any{{"text": "."}},
		})
	}

	return turns, map[string]any{"system_messages": systemMessages}, nil
}

func (c *ChatContext) toAnthropicProviderFormat(opts ChatContextProviderFormatOptions) ([]map[string]any, any, error) {
	messages := make([]map[string]any, 0)
	systemMessages := make([]string, 0)
	currentRole := ""
	content := make([]map[string]any, 0)
	items := inlineMidConversationInstructions(c.Items)

	flush := func() {
		if currentRole == "" || len(content) == 0 {
			return
		}
		messages = append(messages, map[string]any{
			"role":    currentRole,
			"content": content,
		})
		content = make([]map[string]any, 0)
	}

	for _, group := range groupOpenAIToolCalls(items) {
		for _, item := range group.flatten() {
			if msg, ok := item.(*ChatMessage); ok && msg.Role == ChatRoleSystem && msg.TextContent() != "" {
				systemMessages = append(systemMessages, msg.TextContent())
				continue
			}

			role := anthropicItemRole(item)
			if role == "" {
				continue
			}
			if role != currentRole {
				flush()
				currentRole = role
			}
			itemContent, err := anthropicItemContent(item)
			if err != nil {
				return nil, nil, err
			}
			content = append(content, itemContent...)
		}
	}
	flush()

	if opts.injectDummyUserMessage() && (len(messages) == 0 || messages[0]["role"] != "user") {
		messages = append([]map[string]any{{
			"role":    "user",
			"content": []map[string]any{{"text": "(empty)", "type": "text"}},
		}}, messages...)
	}

	if opts.injectTrailingUserMessage() && len(messages) > 0 && messages[len(messages)-1]["role"] == "assistant" {
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": []map[string]any{{"text": " ", "type": "text"}},
		})
	}

	return messages, map[string]any{"system_messages": systemMessages}, nil
}

func (c *ChatContext) toMistralProviderFormat() ([]map[string]any, any, error) {
	entries := make([]map[string]any, 0)
	var instructions any

	for _, group := range groupOpenAIToolCalls(c.Items) {
		if group.message != nil {
			if group.message.Role == ChatRoleSystem || group.message.Role == ChatRoleDeveloper {
				instructions = mistralInstructionContent(group.message)
			} else if entry, err := mistralMessageEntry(group.message); err != nil {
				return nil, nil, err
			} else if entry != nil {
				entries = append(entries, entry)
			}
		}

		for _, toolCall := range group.toolCalls {
			entries = append(entries, map[string]any{
				"type":         "function.call",
				"tool_call_id": toolCall.CallID,
				"name":         toolCall.Name,
				"arguments":    toolCall.Arguments,
			})
		}
		for _, toolOutput := range group.toolOutputs {
			entries = append(entries, map[string]any{
				"type":         "function.result",
				"tool_call_id": toolOutput.CallID,
				"result":       toolOutput.Output,
			})
		}
	}

	return entries, map[string]any{"instructions": instructions}, nil
}

func mistralInstructionContent(msg *ChatMessage) any {
	parts := make([]string, 0, len(msg.Content))
	for _, content := range msg.Content {
		if content.Text != "" {
			parts = append(parts, content.Text)
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return strings.Join(parts, "\n")
}

func (c *ChatContext) toAWSProviderFormat(opts ChatContextProviderFormatOptions) ([]map[string]any, any, error) {
	messages := make([]map[string]any, 0)
	systemMessages := make([]string, 0)
	currentRole := ""
	content := make([]map[string]any, 0)
	items := inlineMidConversationInstructions(c.Items)

	flush := func() {
		if currentRole == "" || len(content) == 0 {
			return
		}
		messages = append(messages, map[string]any{
			"role":    currentRole,
			"content": content,
		})
		content = make([]map[string]any, 0)
	}

	for _, group := range groupOpenAIToolCalls(items) {
		for _, item := range group.flatten() {
			if msg, ok := item.(*ChatMessage); ok && msg.Role == ChatRoleSystem && msg.TextContent() != "" {
				systemMessages = append(systemMessages, msg.TextContent())
				continue
			}

			role := awsItemRole(item)
			if role == "" {
				continue
			}
			if role != currentRole {
				flush()
				currentRole = role
			}
			itemContent, err := awsItemContent(item)
			if err != nil {
				return nil, nil, err
			}
			content = append(content, itemContent...)
		}
	}
	flush()

	if opts.injectDummyUserMessage() && (len(messages) == 0 || messages[0]["role"] != "user") {
		messages = append([]map[string]any{{
			"role":    "user",
			"content": []map[string]any{{"text": "(empty)"}},
		}}, messages...)
	}

	return messages, map[string]any{"system_messages": systemMessages}, nil
}

func inlineMidConversationInstructions(items []ChatItem) []ChatItem {
	converted := make([]ChatItem, 0, len(items))
	firstInstructionSeen := false
	for _, item := range items {
		msg, ok := item.(*ChatMessage)
		if !ok || !isProviderInstructionRole(msg.Role) {
			converted = append(converted, item)
			continue
		}

		if firstInstructionSeen && msg.TextContent() != "" {
			converted = append(converted, &ChatMessage{
				ID:        msg.ID,
				Role:      ChatRoleUser,
				Content:   []ChatContent{{Text: fmt.Sprintf("<instructions>\n%s\n</instructions>", msg.TextContent())}},
				CreatedAt: msg.CreatedAt,
			})
			continue
		}

		firstInstructionSeen = true
		converted = append(converted, item)
	}
	return converted
}

func isProviderInstructionRole(role ChatRole) bool {
	return role == ChatRoleSystem || role == ChatRoleDeveloper
}

type openAIToolCallGroup struct {
	message     *ChatMessage
	toolCalls   []*FunctionCall
	toolOutputs []*FunctionCallOutput
}

func groupOpenAIToolCalls(items []ChatItem) []*openAIToolCallGroup {
	groups := make([]*openAIToolCallGroup, 0)
	groupsByID := make(map[string]*openAIToolCallGroup)
	toolOutputs := make([]*FunctionCallOutput, 0)

	addToGroup := func(groupID string, item ChatItem) {
		group := groupsByID[groupID]
		if group == nil {
			group = &openAIToolCallGroup{}
			groupsByID[groupID] = group
			groups = append(groups, group)
		}
		group.add(item)
	}

	for _, item := range items {
		switch it := item.(type) {
		case *ChatMessage:
			if it.Role == ChatRoleAssistant {
				addToGroup(openAIToolGroupID(it.ID, nil), it)
			} else {
				addToGroup(it.ID, it)
			}
		case *FunctionCall:
			addToGroup(openAIToolGroupID(it.ID, it.GroupID), it)
		case *FunctionCallOutput:
			toolOutputs = append(toolOutputs, it)
		}
	}

	groupsByCallID := make(map[string]*openAIToolCallGroup)
	for _, group := range groups {
		for _, toolCall := range group.toolCalls {
			groupsByCallID[toolCall.CallID] = group
		}
	}
	for _, toolOutput := range toolOutputs {
		if group := groupsByCallID[toolOutput.CallID]; group != nil {
			group.add(toolOutput)
		}
	}
	for _, group := range groups {
		group.removeInvalidToolItems()
	}
	return groups
}

func (g *openAIToolCallGroup) add(item ChatItem) {
	switch it := item.(type) {
	case *ChatMessage:
		g.message = it
	case *FunctionCall:
		g.toolCalls = append(g.toolCalls, it)
	case *FunctionCallOutput:
		g.toolOutputs = append(g.toolOutputs, it)
	}
}

func (g *openAIToolCallGroup) flatten() []ChatItem {
	items := make([]ChatItem, 0, 1+len(g.toolCalls)+len(g.toolOutputs))
	if g.message != nil {
		items = append(items, g.message)
	}
	for _, toolCall := range g.toolCalls {
		items = append(items, toolCall)
	}
	for _, toolOutput := range g.toolOutputs {
		items = append(items, toolOutput)
	}
	return items
}

func (g *openAIToolCallGroup) removeInvalidToolItems() {
	if len(g.toolCalls) == len(g.toolOutputs) {
		return
	}

	callIDs := make(map[string]struct{}, len(g.toolCalls))
	outputIDs := make(map[string]struct{}, len(g.toolOutputs))
	validCallIDs := make(map[string]struct{})
	for _, toolCall := range g.toolCalls {
		callIDs[toolCall.CallID] = struct{}{}
	}
	for _, toolOutput := range g.toolOutputs {
		outputIDs[toolOutput.CallID] = struct{}{}
	}
	for callID := range callIDs {
		if _, ok := outputIDs[callID]; ok {
			validCallIDs[callID] = struct{}{}
		}
	}

	validCalls := make([]*FunctionCall, 0, len(g.toolCalls))
	validOutputs := make([]*FunctionCallOutput, 0, len(g.toolOutputs))
	for _, toolCall := range g.toolCalls {
		if _, ok := validCallIDs[toolCall.CallID]; ok {
			validCalls = append(validCalls, toolCall)
		}
	}
	for _, toolOutput := range g.toolOutputs {
		if _, ok := validCallIDs[toolOutput.CallID]; ok {
			validOutputs = append(validOutputs, toolOutput)
		}
	}

	g.toolCalls = validCalls
	g.toolOutputs = validOutputs
}

func openAIToolGroupID(itemID string, groupID *string) string {
	if groupID != nil && *groupID != "" {
		return *groupID
	}
	for i, r := range itemID {
		if r == '/' {
			return itemID[:i]
		}
	}
	return itemID
}

func openAIChatMessage(msg *ChatMessage) (map[string]any, error) {
	content, err := openAIChatContent(msg.Content)
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"role":    string(msg.Role),
		"content": content,
	}
	if extra := openAIExtraContent(msg.Extra); len(extra) > 0 {
		result["extra_content"] = extra
	}
	return result, nil
}

func openAIChatContent(content []ChatContent) (any, error) {
	parts := make([]map[string]any, 0)
	textContent := ""
	for _, item := range content {
		if text := chatContentText(item); text != "" {
			if textContent != "" {
				textContent += "\n"
			}
			textContent += text
		}
		if item.Image != nil {
			part, err := openAIImageContent(item.Image)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, part)
			}
		}
	}
	if len(parts) == 0 {
		return textContent, nil
	}
	if textContent != "" {
		parts = append(parts, map[string]any{
			"type": "text",
			"text": textContent,
		})
	}
	return parts, nil
}

func openAIImageContent(image *ImageContent) (map[string]any, error) {
	img, err := SerializeImage(image)
	if err != nil {
		return nil, err
	}
	url := img.ExternalURL
	if url == "" {
		url = fmt.Sprintf("data:%s;base64,%s", img.MIMEType, base64.StdEncoding.EncodeToString(img.DataBytes))
	}
	return map[string]any{
		"type": "image_url",
		"image_url": map[string]any{
			"url":    url,
			"detail": img.InferenceDetail,
		},
	}, nil
}

func openAIResponsesMessage(msg *ChatMessage) (map[string]any, error) {
	content, err := openAIResponsesContent(msg.Content)
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"role":    string(msg.Role),
		"content": content,
	}
	if msg.Role == ChatRoleAssistant {
		if openAIExtra, _ := msg.Extra["openai"].(map[string]any); openAIExtra != nil {
			if phase, ok := openAIExtra["phase"]; ok && phase != nil {
				result["phase"] = phase
			}
		}
	}
	return result, nil
}

func openAIResponsesContent(content []ChatContent) (any, error) {
	parts := make([]map[string]any, 0)
	textContent := ""
	for _, item := range content {
		if text := chatContentText(item); text != "" {
			if textContent != "" {
				textContent += "\n"
			}
			textContent += text
		}
		if item.Image != nil {
			part, err := openAIResponsesImageContent(item.Image)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, part)
			}
		}
	}
	if len(parts) == 0 {
		return textContent, nil
	}
	if textContent != "" {
		parts = append(parts, map[string]any{
			"type": "input_text",
			"text": textContent,
		})
	}
	return parts, nil
}

func openAIResponsesImageContent(image *ImageContent) (map[string]any, error) {
	img, err := SerializeImage(image)
	if err != nil {
		return nil, err
	}
	url := img.ExternalURL
	if url == "" {
		url = fmt.Sprintf("data:%s;base64,%s", img.MIMEType, base64.StdEncoding.EncodeToString(img.DataBytes))
	}
	return map[string]any{
		"type":      "input_image",
		"image_url": url,
		"detail":    img.InferenceDetail,
	}, nil
}

func openAIResponsesToolCall(toolCall *FunctionCall) map[string]any {
	return map[string]any{
		"call_id":   toolCall.CallID,
		"type":      "function_call",
		"name":      toolCall.Name,
		"arguments": toolCall.Arguments,
	}
}

func openAIResponsesToolOutput(toolOutput *FunctionCallOutput) map[string]any {
	return map[string]any{
		"type":    "function_call_output",
		"call_id": toolOutput.CallID,
		"output":  toolOutput.Output,
	}
}

func mistralMessageEntry(msg *ChatMessage) (map[string]any, error) {
	content, err := mistralMessageContent(msg)
	if err != nil {
		return nil, err
	}
	switch msg.Role {
	case ChatRoleUser:
		return map[string]any{
			"type":    "message.input",
			"role":    "user",
			"content": content,
		}, nil
	case ChatRoleAssistant:
		return map[string]any{
			"type":    "message.output",
			"role":    "assistant",
			"content": content,
		}, nil
	default:
		return nil, nil
	}
}

func mistralMessageContent(msg *ChatMessage) (any, error) {
	parts := make([]map[string]any, 0)
	textContent := ""
	for _, item := range msg.Content {
		if text := chatContentText(item); text != "" {
			if textContent != "" {
				textContent += "\n"
			}
			textContent += text
		}
		if item.Image != nil {
			part, err := mistralImageContent(item.Image)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, part)
			}
		}
	}
	if len(parts) == 0 {
		return textContent, nil
	}
	if textContent != "" {
		parts = append(parts, map[string]any{
			"type": "text",
			"text": textContent,
		})
	}
	return parts, nil
}

func mistralImageContent(image *ImageContent) (map[string]any, error) {
	img, err := SerializeImage(image)
	if err != nil {
		return nil, err
	}
	url := img.ExternalURL
	if url == "" {
		url = fmt.Sprintf("data:%s;base64,%s", img.MIMEType, base64.StdEncoding.EncodeToString(img.DataBytes))
	}
	return map[string]any{
		"type":      "image_url",
		"image_url": url,
	}, nil
}

func openAIToolCall(toolCall *FunctionCall) map[string]any {
	result := map[string]any{
		"id":   toolCall.CallID,
		"type": "function",
		"function": map[string]any{
			"name":      toolCall.Name,
			"arguments": toolCall.Arguments,
		},
	}
	if extra := openAIExtraContent(toolCall.Extra); len(extra) > 0 {
		result["extra_content"] = extra
	}
	return result
}

func openAIExtraContent(extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	filtered := make(map[string]any)
	for _, key := range []string{"google", "livekit", "xai"} {
		if value, ok := extra[key]; ok && openAIExtraContentValue(value) {
			filtered[key] = value
		}
	}
	return filtered
}

func openAIExtraContentValue(value any) bool {
	if value == nil {
		return false
	}
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v != ""
	case int:
		return v != 0
	case int8:
		return v != 0
	case int16:
		return v != 0
	case int32:
		return v != 0
	case int64:
		return v != 0
	case uint:
		return v != 0
	case uint8:
		return v != 0
	case uint16:
		return v != 0
	case uint32:
		return v != 0
	case uint64:
		return v != 0
	case float32:
		return v != 0
	case float64:
		return v != 0
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice:
		return rv.Len() > 0
	}
	return true
}

func googleItemRole(item ChatItem) string {
	switch it := item.(type) {
	case *ChatMessage:
		if it.Role == ChatRoleAssistant {
			return "model"
		}
		return "user"
	case *FunctionCall:
		return "model"
	case *FunctionCallOutput:
		return "tool"
	default:
		return ""
	}
}

func googleItemParts(item ChatItem, opts ChatContextProviderFormatOptions) ([]map[string]any, error) {
	switch it := item.(type) {
	case *ChatMessage:
		parts := make([]map[string]any, 0, len(it.Content))
		for _, content := range it.Content {
			if text := chatContentText(content); text != "" {
				parts = append(parts, map[string]any{"text": text})
			}
			if content.Image != nil {
				if part := googleImagePart(content.Image); part != nil {
					parts = append(parts, part)
				}
			}
		}
		return parts, nil
	case *FunctionCall:
		args, err := parseProviderFunctionArguments(it)
		if err != nil {
			return nil, err
		}
		part := map[string]any{
			"function_call": map[string]any{
				"id":   it.CallID,
				"name": it.Name,
				"args": args,
			},
		}
		if opts.ThoughtSignatures != nil {
			if signature, ok := opts.ThoughtSignatures[it.CallID]; ok {
				part["thought_signature"] = signature
			}
		}
		return []map[string]any{part}, nil
	case *FunctionCallOutput:
		responseKey := "output"
		if it.IsError {
			responseKey = "error"
		}
		return []map[string]any{{
			"function_response": map[string]any{
				"id":   it.CallID,
				"name": it.Name,
				"response": map[string]any{
					responseKey: it.Output,
				},
			},
		}}, nil
	default:
		return nil, nil
	}
}

func googleImagePart(image *ImageContent) map[string]any {
	img, err := SerializeImage(image)
	if err != nil {
		return nil
	}
	if img.ExternalURL == "" {
		return map[string]any{
			"inline_data": map[string]any{
				"data":      img.DataBytes,
				"mime_type": img.MIMEType,
			},
		}
	}
	mimeType := img.MIMEType
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	return map[string]any{
		"file_data": map[string]any{
			"file_uri":  img.ExternalURL,
			"mime_type": mimeType,
		},
	}
}

func anthropicItemRole(item ChatItem) string {
	switch it := item.(type) {
	case *ChatMessage:
		if it.Role == ChatRoleAssistant {
			return "assistant"
		}
		return "user"
	case *FunctionCall:
		return "assistant"
	case *FunctionCallOutput:
		return "user"
	default:
		return ""
	}
}

func anthropicItemContent(item ChatItem) ([]map[string]any, error) {
	switch it := item.(type) {
	case *ChatMessage:
		content := make([]map[string]any, 0, len(it.Content))
		for _, item := range it.Content {
			if text := chatContentText(item); text != "" {
				content = append(content, map[string]any{
					"text": text,
					"type": "text",
				})
			}
			if item.Image != nil {
				if image := anthropicImageContent(item.Image); image != nil {
					content = append(content, image)
				}
			}
		}
		return content, nil
	case *FunctionCall:
		input, err := parseProviderFunctionArguments(it)
		if err != nil {
			return nil, err
		}
		return []map[string]any{{
			"id":    it.CallID,
			"type":  "tool_use",
			"name":  it.Name,
			"input": input,
		}}, nil
	case *FunctionCallOutput:
		return []map[string]any{{
			"tool_use_id": it.CallID,
			"type":        "tool_result",
			"content":     anthropicToolResultContent(it.Output),
			"is_error":    it.IsError,
		}}, nil
	default:
		return nil, nil
	}
}

func anthropicImageContent(image *ImageContent) map[string]any {
	img, err := SerializeImage(image)
	if err != nil {
		return nil
	}
	if img.ExternalURL == "" {
		return map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"data":       base64.StdEncoding.EncodeToString(img.DataBytes),
				"media_type": img.MIMEType,
			},
		}
	}
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type": "url",
			"url":  img.ExternalURL,
		},
	}
}

func anthropicToolResultContent(output string) any {
	var parsed []any
	if err := json.Unmarshal([]byte(output), &parsed); err == nil {
		return parsed
	}
	return output
}

func awsItemRole(item ChatItem) string {
	switch it := item.(type) {
	case *ChatMessage:
		if it.Role == ChatRoleAssistant {
			return "assistant"
		}
		return "user"
	case *FunctionCall:
		return "assistant"
	case *FunctionCallOutput:
		return "user"
	default:
		return ""
	}
}

func awsItemContent(item ChatItem) ([]map[string]any, error) {
	switch it := item.(type) {
	case *ChatMessage:
		content := make([]map[string]any, 0, len(it.Content))
		for _, item := range it.Content {
			if text := chatContentText(item); text != "" {
				content = append(content, map[string]any{"text": text})
			}
			if item.Image != nil {
				if part := awsImageContent(item.Image); part != nil {
					content = append(content, part)
				}
			}
		}
		return content, nil
	case *FunctionCall:
		input, err := parseProviderFunctionArguments(it)
		if err != nil {
			return nil, err
		}
		return []map[string]any{{
			"toolUse": map[string]any{
				"toolUseId": it.CallID,
				"name":      it.Name,
				"input":     input,
			},
		}}, nil
	case *FunctionCallOutput:
		return []map[string]any{{
			"toolResult": map[string]any{
				"toolUseId": it.CallID,
				"content": []map[string]any{
					{"text": it.Output},
				},
				"status": "success",
			},
		}}, nil
	default:
		return nil, nil
	}
}

func parseProviderFunctionArguments(call *FunctionCall) (map[string]any, error) {
	args := map[string]any{}
	if call.Arguments == "" {
		return args, nil
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
		return nil, fmt.Errorf("parse function arguments for %s: %w", call.Name, err)
	}
	return args, nil
}

func awsImageContent(image *ImageContent) map[string]any {
	img, err := SerializeImage(image)
	if err != nil || img.ExternalURL != "" {
		return nil
	}
	return map[string]any{
		"image": map[string]any{
			"format": "jpeg",
			"source": map[string]any{
				"bytes": img.DataBytes,
			},
		},
	}
}

func validateAWSProviderImages(items []ChatItem) error {
	for _, item := range items {
		msg, ok := item.(*ChatMessage)
		if !ok {
			continue
		}
		for _, content := range msg.Content {
			if content.Image == nil {
				continue
			}
			image, err := SerializeImage(content.Image)
			if err != nil {
				return err
			}
			if image.ExternalURL != "" {
				return fmt.Errorf("%s", "external_url is not supported by AWS Bedrock.")
			}
		}
	}
	return nil
}

func validateProviderImages(items []ChatItem) error {
	for _, item := range items {
		msg, ok := item.(*ChatMessage)
		if !ok {
			continue
		}
		for _, content := range msg.Content {
			if content.Image == nil {
				continue
			}
			if _, err := SerializeImage(content.Image); err != nil {
				return err
			}
		}
	}
	return nil
}

func openAIToolOutput(toolOutput *FunctionCallOutput) map[string]any {
	return map[string]any{
		"role":         "tool",
		"tool_call_id": toolOutput.CallID,
		"content":      toolOutput.Output,
	}
}
