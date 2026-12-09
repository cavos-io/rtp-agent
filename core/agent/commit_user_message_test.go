package agent

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/cavos-io/rtp-agent/core/llm"
)

func TestCommitUserMessageStampsSpeechStart(t *testing.T) {
	agent := NewAgent("test")
	session := NewAgentSession(agent, nil, AgentSessionOptions{})
	session.ChatCtx = llm.NewChatContext()
	activity := NewAgentActivity(agent, session)

	origin := time.Unix(1_700_000_000, 0)
	reask := &llm.ChatMessage{Role: llm.ChatRoleAssistant, Content: []llm.ChatContent{{Text: "please repeat"}}, CreatedAt: origin.Add(4 * time.Second)}
	agent.ChatCtx.Append(reask)
	session.ChatCtx.Insert(reask)

	user := &llm.ChatMessage{
		Role:      llm.ChatRoleUser,
		Content:   []llm.ChatContent{{Text: "yes correct"}},
		CreatedAt: origin.Add(6 * time.Second),
		Metrics:   map[string]any{"started_speaking_at": timeToUnixSeconds(origin.Add(time.Second))},
	}
	activity.commitUserMessage(user)

	if want := origin.Add(time.Second); !user.CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %v, want speech start %v", user.CreatedAt, want)
	}
	if items := agent.ChatCtx.Items; len(items) != 2 || items[0] != reask || items[1] != user {
		t.Fatalf("agent ChatCtx order = %#v, want LLM order unchanged (reask, user)", items)
	}
	if items := session.History().Items; len(items) != 2 || items[0] != user || items[1] != reask {
		t.Fatalf("session history order = %#v, want speech order (user, reask)", items)
	}
}

func TestCommitUserMessageWithSharedContextKeepsLaterRepliesAfterUser(t *testing.T) {
	agent := NewAgent("test")
	session := NewAgentSession(agent, nil, AgentSessionOptions{})
	session.ChatCtx = agent.ChatCtx
	activity := NewAgentActivity(agent, session)

	origin := time.Unix(1_700_000_000, 0)
	greeting := &llm.ChatMessage{Role: llm.ChatRoleAssistant, Content: []llm.ChatContent{{Text: "hello"}}, CreatedAt: origin}
	reask := &llm.ChatMessage{Role: llm.ChatRoleAssistant, Content: []llm.ChatContent{{Text: "please repeat"}}, CreatedAt: origin.Add(4 * time.Second)}
	agent.ChatCtx.Append(greeting)
	agent.ChatCtx.Append(reask)

	user := &llm.ChatMessage{
		Role:      llm.ChatRoleUser,
		Content:   []llm.ChatContent{{Text: "yes correct"}},
		CreatedAt: origin.Add(6 * time.Second),
		Metrics:   map[string]any{"started_speaking_at": timeToUnixSeconds(origin.Add(time.Second))},
	}
	activity.commitUserMessage(user)
	reply := &llm.ChatMessage{Role: llm.ChatRoleAssistant, Content: []llm.ChatContent{{Text: "thanks"}}, CreatedAt: origin.Add(7 * time.Second)}
	session.EmitConversationItemAdded(reply)

	if items := agent.ChatCtx.Items; len(items) != 4 || items[0] != greeting || items[1] != reask || items[2] != user || items[3] != reply {
		t.Fatalf("shared ChatCtx = %#v, want greeting, reask, user, reply", items)
	}
}

func TestCommitUserMessageKeepsCommitTimeForUnusableSpeechStart(t *testing.T) {
	origin := time.Unix(1_700_000_000, 0)
	committedAt := origin.Add(10 * time.Second)
	previousUserAt := origin.Add(5 * time.Second)
	cases := map[string]map[string]any{
		"missing":          nil,
		"zero":             {"started_speaking_at": 0.0},
		"after commit":     {"started_speaking_at": timeToUnixSeconds(committedAt.Add(time.Second))},
		"before last user": {"started_speaking_at": timeToUnixSeconds(previousUserAt.Add(-time.Second))},
		"wrong type":       {"started_speaking_at": "soon"},
		"nan":              {"started_speaking_at": math.NaN()},
		"positive inf":     {"started_speaking_at": math.Inf(1)},
		"negative inf":     {"started_speaking_at": math.Inf(-1)},
		"negative":         {"started_speaking_at": -1.0},
	}
	for _, firstTurn := range []bool{false, true} {
		for name, metrics := range cases {
			if firstTurn && name == "before last user" {
				continue
			}
			t.Run(fmt.Sprintf("%s/first turn %t", name, firstTurn), func(t *testing.T) {
				agent := NewAgent("test")
				activity := NewAgentActivity(agent, NewAgentSession(agent, nil, AgentSessionOptions{}))
				if !firstTurn {
					agent.ChatCtx.Append(&llm.ChatMessage{Role: llm.ChatRoleUser, Content: []llm.ChatContent{{Text: "earlier"}}, CreatedAt: previousUserAt})
				}
				user := &llm.ChatMessage{Role: llm.ChatRoleUser, Content: []llm.ChatContent{{Text: "later"}}, CreatedAt: committedAt, Metrics: metrics}

				activity.commitUserMessage(user)

				if !user.CreatedAt.Equal(committedAt) {
					t.Fatalf("CreatedAt = %v, want commit time %v", user.CreatedAt, committedAt)
				}
			})
		}
	}
}
