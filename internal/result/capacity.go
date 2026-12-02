package result

// geminiAgent is the agent id whose stops read in Antigravity's terms.
const geminiAgent = "gemini"

func UsageLimitSummary(message string) string {
	summary := "stopped: usage_limited"
	if message != "" {
		summary += "; " + message
	}
	return summary + "; not retried by --retry-capacity; usage limits clear at the reset or on an account switch"
}

// CapacitySummary words a capacity stop for the agent that met it.
func CapacitySummary(agent, session string) string {
	summary := "stopped: " + string(StatusCapacity)
	if agent == geminiAgent {
		summary += "; Antigravity is busy or turned the account away for a while"
		if session != "" {
			summary += "; resumable with peeragent --agent gemini --resume " + session
		}
		return summary
	}
	if session != "" {
		summary += "; resumable with --resume " + session
	}
	return summary + "; use --retry-capacity N to retry automatically"
}

// OutputLimitSummary words an output-limit stop for the agent that met it.
func OutputLimitSummary(agent, session string) string {
	if agent == geminiAgent {
		summary := "stopped: the model's output limit"
		if session != "" {
			summary += "; resumable with peeragent --agent gemini --resume " + session + " \"Continue.\""
		}
		return summary
	}
	summary := "stopped: Codex max_output_tokens limit"
	if session != "" {
		summary += "; resumable with peeragent --agent codex --resume " + session + " \"Continue.\""
	}
	return summary
}

// RecoverySummary keeps resumable non-capacity stops consistent across result,
// single-job status and multi-job status responses.
func RecoverySummary(agent string, status Status, session string) string {
	summary := "stopped: " + string(status)
	switch {
	case status == StatusAuthRequired && agent == geminiAgent:
		summary += "; Antigravity needs signing in again, or Google wants the account verified (failure_reason says which)"
	case status == StatusAuthRequired:
		summary += "; Codex login needs refreshing; sign in again if needed"
	case status == StatusInterrupted && agent == geminiAgent:
		summary += "; the Antigravity turn was cut short"
	case status == StatusInterrupted && (agent == "" || agent == "codex"):
		summary += "; Codex could not record its rollout"
	}
	if session != "" {
		if agent == geminiAgent {
			return summary + "; resumable with peeragent --agent gemini --resume " + session
		}
		summary += "; resumable with --resume " + session
	}
	return summary
}
