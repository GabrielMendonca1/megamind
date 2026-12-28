package labels

import (
	"cmp"
	"fmt"
)

// Task is the label of the first instruction mm hands to a session it opened
// for a task (start_session or a hub open). The child reports to its
// origin with reply_request and mm returns its last message when it does not
// (Result). One of a company (tracked) goes back through its server; without
// either it reports where its instructions say.
func Task(id, fromLabel, fromHarness, fromSession, company string, tracked bool) string {
	if fromSession != "" {
		return fmt.Sprintf("[megamind] task from session %s (%s, %s) [agent, this computer] · "+goesBack+" · id %s",
			cmp.Or(fromLabel, "?"), cmp.Or(fromHarness, "agent"), fromSession, "it", id)
	}
	if company != "" && tracked {
		return fmt.Sprintf("[megamind] task from the %s hub · "+goesBack+" · id %s", company, "whoever opened this session", id)
	}
	if company != "" {
		return fmt.Sprintf("[megamind] task from the %s hub · id %s", company, id)
	}
	return "[megamind] task · id " + id
}

const goesBack = "your last message goes back to %s; finish with reply_request (done or failed, with the result)"

// OwnerTask is the label of the first words of a session its owner opened
// through their own agent: their message, whose answer goes back to them.
func OwnerTask(id, name, company, project string) string {
	where := "company " + company
	if project != "" && project != "unscoped" {
		where += " · project " + project
	}
	return fmt.Sprintf("[megamind] message from %s [person] · %s · "+goesBack+" · id %s", name, where, "them", id)
}

// Result is the label of the answer to a task given with start_session. It
// says how the answer came about: only a report is a result.
func Result(id, fromLabel, fromHarness, fromSession, task, state, endedBy string, interrupted, excerpt bool) string {
	what, how := ended(task, state, endedBy, interrupted, excerpt)
	from := "a session you started"
	if fromSession != "" {
		from = fmt.Sprintf("session %s (%s, %s)", cmp.Or(fromLabel, "?"), cmp.Or(fromHarness, "agent"), fromSession)
	}
	return fmt.Sprintf("[megamind] %s from %s [agent, this computer] · %s · id %s", what, from, how, id)
}

// ended says how the answer to a task came about, on this computer or in a
// company (Hub).
func ended(task, state, endedBy string, interrupted, excerpt bool) (what, how string) {
	what = "result"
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
	return what, how
}
