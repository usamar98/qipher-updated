// Package agentproto defines the wire format between the host and the
// in-sandbox agent (envd). Each message is one JSON object per line.
package agentproto

// Port is the vsock port envd listens on inside the microVM.
const Port = 5000

// Request asks the agent to run a shell command.
type Request struct {
	Cmd string `json:"cmd"`
}

// Response carries the result of a Request.
type Response struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}
