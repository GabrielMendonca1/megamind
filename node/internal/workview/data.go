package workview

// Overview is GET /person/work.
type Overview struct {
	Company   string
	People    []Person
	Projects  []Project
	Tasks     []Listed
	Approvals []Approval
}

// Listed is a task in the overview.
type Listed struct {
	Task, Title, By, Project, State, At string
	Workers                             int
	Spent                               float64 `json:"spent_usd"`
}

type Person struct {
	ID, Name string
	Color    int
}

type Project struct {
	Project                 string
	Working, Runs, Sessions int
	Marks                   []Mark
}

// Mark is one run or session of a person in a project.
type Mark struct {
	By            string
	Live, Session bool
}

type Approval struct {
	ID, Title, Why, Project, Computer, Command, Commit, Files, Diff string
	Reviewed                                                        string `json:"reviewed_by"`
	Cut                                                             bool
}

// Task is GET /person/work?task=.
type Task struct {
	Task, Title, Goal, Project, By, State, Result, Branch string
	Version                                               int
	Spent                                                 float64 `json:"spent_usd"`
	Budget                                                float64 `json:"budget_usd"`
	FrozenBy                                              string  `json:"project_frozen_by"`
	Workers                                               []Worker
	Corrections                                           []struct {
		N        int
		By, Text string
	}
}

type Worker struct {
	ID, Title, State, Access, Model, Result string
	Version                                 int
	AcceptedBy                              string `json:"accepted_by"`
	Runs                                    []Run  `json:"run_list"`
}

type Run struct {
	Run, Model string
	Cost       float64 `json:"cost_usd"`
	Live       bool
}
