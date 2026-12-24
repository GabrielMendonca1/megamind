package labels

import "fmt"

// Task is the label of the first instruction mm hands to a session it opened
// for a task (start_session or a hub open). The child reports to its
// origin with reply_request and mm returns its last message when it does not
// (Result); without an origin it reports where its instructions say.
func Task(id, fromLabel, fromHarness, fromSession, company string) string {
	if fromSession != "" {
		return fmt.Sprintf("[megamind] task from session %s (%s, %s) [agent, this computer] · your last message goes back to it; finish with reply_request (done or failed, with the result) · id %s",
			first(fromLabel, "?"), first(fromHarness, "agent"), fromSession, id)
	}
	if company != "" {
		return fmt.Sprintf("[megamind] task from the %s hub · id %s", company, id)
	}
	return "[megamind] task · id " + id
}

// Result is the label of the answer to a task given with start_session. It
// says how the answer came about: only a report is a result.
func Result(id, fromLabel, fromHarness, fromSession, task, state, endedBy string, interrupted, excerpt bool) string {
	what := "result"
	how := ""
	switch endedBy {
	case "reported":
		how = "your task " + task + " is " + state
	case "turn_ended":
		what = "last message"
		how = "it stopped without reporting"
		if interrupted {
			how = "a person interrupted it"
		}
		how += ": not a confirmed result, it may be a question · your task " + task + " is still open"
	case "error":
		what = "last message"
		how = "its turn ended with an error · your task " + task + " is still open"
	case "crashed":
		how = "your task " + task + " failed: its process ended without a report"
	case "never_started":
		how = "your task " + task + " failed: the session never started"
	default:
		how = "your task " + task + " failed: the session closed without a report"
	}
	if excerpt {
		how += " · short excerpt, read more with read_session"
	}
	from := "a session you started"
	if fromSession != "" {
		from = fmt.Sprintf("session %s (%s, %s)", first(fromLabel, "?"), first(fromHarness, "agent"), fromSession)
	}
	return fmt.Sprintf("[megamind] %s from %s [agent, this computer] · %s · id %s", what, from, how, id)
}
