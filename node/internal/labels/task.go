package labels

import "fmt"

// Task is the label of the first instruction mm hands to a session it opened
// for a task (start_session or a hub open). The child answers its origin with
// send_message; without an origin it reports where its instructions say.
func Task(id, fromLabel, fromHarness, fromSession, company string) string {
	if fromSession != "" {
		return fmt.Sprintf("[megamind] task from session %s (%s, %s) [agent, this computer] · send the result with send_message when done · id %s",
			first(fromLabel, "?"), first(fromHarness, "agent"), fromSession, id)
	}
	if company != "" {
		return fmt.Sprintf("[megamind] task from the %s hub · id %s", company, id)
	}
	return "[megamind] task · id " + id
}
