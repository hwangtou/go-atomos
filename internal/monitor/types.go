// Package monitor defines the common JSON format for the node and atomosctl.
package monitor

import "encoding/json"

// Readiness reports process and cluster admission status. Revision is a
// decimal string to preserve all 64 bits in browsers.
type Readiness struct {
	Live, Serving, Placement bool
	Reasons                  []string
	WatchRevision            string
	WatchAgeMS               int64
}

// Node is a point-in-time runtime inventory.
type Node struct {
	RuntimeVersion               string
	Managed, Administer          bool
	Directory                    []DirectoryEntry
	Shards                       []ShardStatus
	Changes                      []Change
	WaitPaths                    []string
	Weight                       uint32
	Capacity                     int
	ClusterError                 string
	Readiness                    Readiness
	Cosmos, Node, Startup, State string
	Peers                        []string
	Healthy                      bool
	UptimeSec                    int64
	Goroutines                   int
	HeapBytes                    uint64
	Actors                       []Actor
	Waits                        []Wait
	Events                       []Event
	Cycles, Timeouts             uint64
}

// Actor includes both elements and atoms. IDs are strings to preserve precision.
type Actor struct {
	Element, Atom, Instance, State, Handling string
	Incarnation, Fence                       string
	Shard                                    uint32
	Queue                                    uint32
	Pending                                  int
	IdleMS, BusyMS                           int64
	Inspect, Edit                            bool
}

// Wait is an active, blocking operation.
type Wait struct {
	ID, From, To, Kind, Method string
	Turn                       uint64
	ElapsedMS                  int64
}

// Event is a diagnostic without application payloads.
type Event struct {
	Time, Kind, From, To, Method, Chain string
}

// View carries only the state the application intentionally exposes.
type View struct {
	Profile  *Profile `json:"Profile,omitempty"`
	Revision string
	Data     json.RawMessage
	Editable bool
}

// DirectoryEntry is a durable actor record, including unavailable actors.
type DirectoryEntry struct {
	Element, Atom, Node, Recovery, State string
	Shard                                uint32
}

// ShardStatus separates authoritative routing from a proposed destination.
type ShardStatus struct {
	Shard                                           uint32
	Owner, Fence, Target, Phase, Operation, Failure string
	Actors                                          int
}

// Change is one phase of an approved operation.
type Change struct {
	ID, Operator, Source, Target, Phase, Failure, Updated string
	Shard                                                 uint32
}

// Profile describes one opted-in handler and its application-visible state.
type Profile struct {
	Language, Version, Persistence string
	Healthy                        bool
	MemoryBytes                    uint64
	Visible, Editable              []string
	Constraints                    map[string]string
	Schema                         json.RawMessage
}
