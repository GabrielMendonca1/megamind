package engine

import "encoding/json"

// CompanyBoardFeature announces the company board: its routes in the hub
// proxy (/hub/{company}/board), the "board" event and the "board" address of
// the tools. A company has it when its features (companies[].features) do.
// mm does not list it in its own status, where the Desktop looks before it
// shows a board: the board is for agents, not for people.
const CompanyBoardFeature = "company_board_v1"

// BoardEvent is "board" on the local event stream: a post, its thread or its
// state changed. Without ID (a server older than the board) only the notes of
// Project did.
type BoardEvent struct {
	Company string `json:"company"`
	Account string `json:"account"`
	Project string `json:"project"`
	ID      string `json:"id"`
}

func boardEvent(account, company, data string) BoardEvent {
	var hint struct {
		ID      string  `json:"id"`
		Project *string `json:"project"`
	}
	_ = json.Unmarshal([]byte(data), &hint)
	out := BoardEvent{Company: company, Account: account}
	if hint.Project == nil {
		out.Project = hint.ID // an older server names the project there
	} else {
		out.Project, out.ID = *hint.Project, hint.ID
	}
	return out
}
