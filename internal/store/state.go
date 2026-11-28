package store

// State is a node's lifecycle state.
type State string

const (
	Idle    State = "idle"
	Working State = "working"
	Asking  State = "asking"
	Silent  State = "silent"
	Landing State = "landing"
	Held    State = "held"
	Blocked State = "blocked"
	Stopped State = "stopped"
	Done    State = "done"
)

// transitions is the whole state machine: from -> the states it may move to.
// Every live state may also stay where it is (a progress update); done is final.
var transitions = map[State][]State{
	Idle:    {Working, Asking, Blocked, Stopped, Done},
	Working: {Idle, Asking, Silent, Landing, Held, Blocked, Stopped, Done},
	Asking:  {Working, Silent, Blocked, Stopped, Done},
	Silent:  {Working, Asking, Blocked, Stopped, Done},
	Landing: {Working, Held, Blocked, Stopped, Done},
	Held:    {Working, Landing, Stopped, Done},
	Blocked: {Working, Asking, Landing, Stopped, Done},
	Stopped: {Working, Done},
	Done:    nil,
}

// Valid reports whether s is a known state.
func (s State) Valid() bool {
	_, ok := transitions[s]
	return ok
}

// Legal reports whether a node in from may move to to.
func Legal(from, to State) bool {
	if !from.Valid() || !to.Valid() {
		return false
	}
	if from == to {
		return from != Done
	}
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}
