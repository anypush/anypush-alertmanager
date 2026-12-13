package bridge

import (
	"time"

	"github.com/anypush/anypush-alertmanager/internal/payload"
	"github.com/anypush/anypush-alertmanager/internal/silence"
)

// Group is one alert group as the bridge tracks it, keyed by Alertmanager's groupKey.
type Group struct {
	Key    string           `json:"key"`
	Source payload.Source   `json:"source"`
	Msg    *payload.Message `json:"msg"`

	Hash   string    `json:"hash"`    // the last notification's content, for dropping duplicates
	HashAt time.Time `json:"hash_at"` // when it came

	Status      string    `json:"status"` // firing, resolved
	FiringSince time.Time `json:"firing_since"`
	ResolvedAt  time.Time `json:"resolved_at,omitzero"`
	Updated     time.Time `json:"updated"`

	// The open question, when there is one.
	AskID    int64     `json:"ask_id,omitempty"`
	AskAt    time.Time `json:"ask_at,omitzero"`
	AskSends int       `json:"ask_sends"` // questions sent for this group, ever: part of the idempotency key
	Rang     bool      `json:"rang"`      // the phone rang for this firing episode
	Pushed   bool      `json:"pushed"`    // something reached the phone for this episode: a resolved push follows
	InDigest bool      `json:"in_digest"` // waiting in the storm digest instead of a question of its own

	Ack     *Ack `json:"ack,omitempty"`      // the ack or snooze in force
	LastAck *Ack `json:"last_ack,omitempty"` // the one that ended while it still fired

	Agent *AgentState `json:"agent,omitempty"`
}

// Ack kinds.
const (
	KindAck    = "ack"
	KindSnooze = "snooze"
	KindLocal  = "local"
)

// Ack is an answer in force.
type Ack struct {
	Kind     string              `json:"kind"`
	By       string              `json:"by"`
	At       time.Time           `json:"at"`
	Until    time.Time           `json:"until"` // the snooze's end, or the ack's ceiling (At + ack.max)
	EndsAt   time.Time           `json:"ends_at,omitzero"`
	Silences []string            `json:"silences,omitempty"`
	Matchers [][]silence.Matcher `json:"matchers,omitempty"`
	Grafana  bool                `json:"grafana,omitempty"`
	AskID    int64               `json:"ask_id"`
	StillFor time.Duration       `json:"still_for,omitempty"` // set when an ack ran to its ceiling
}

// AgentState is the agent hook's work on a group.
type AgentState struct {
	Instruction string    `json:"instruction"`
	By          string    `json:"by"`
	At          time.Time `json:"at"`
	Runs        int       `json:"runs"`
	FollowUps   int       `json:"follow_ups"`
	AskID       int64     `json:"ask_id,omitempty"` // the agent's open question
	AskAt       time.Time `json:"ask_at,omitzero"`
	Question    string    `json:"question,omitempty"`
	Running     bool      `json:"running"`
}

// Open says whether the group has a question waiting.
func (g *Group) Open() bool { return g.AskID > 0 }
