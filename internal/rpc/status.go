package rpc

import (
	"errors"

	"github.com/dkmnx/recollect/internal/jobs"
)

// LimitsView reports the effective store limits.
type LimitsView struct {
	ProjectSoftBytes int `json:"projectSoftBytes"`
	UserInjectBytes  int `json:"userInjectBytes"`
	PagesInjectBytes int `json:"pagesInjectBytes"`
	MaxSearchResults int `json:"maxSearchResults"`
	MaxDigests       int `json:"maxDigests"`
	DigestTTLDays    int `json:"digestTTLDays"`
}

// StatusSnapshot is the store- and job-derived status shared by the engine
// protocol and the MCP server. Transport-owned fields stay out of it.
type StatusSnapshot struct {
	Pending          int            `json:"pending"`
	Conflicts        int            `json:"conflicts"`
	JobStates        map[string]int `json:"jobStates"`
	PrivacyBlocked   int            `json:"privacyBlocked"`
	Facts            int            `json:"facts"`
	UserBytes        int            `json:"userBytes"`
	Digests          int            `json:"digests"`
	PagesNeedRefresh []string       `json:"pagesNeedRefresh"`
	Limits           LimitsView     `json:"limits"`
}

// CollectStatus reads the store and job state once. A read failure is returned
// so zero pending work is never reported during an outage.
func CollectStatus(deps Deps) (StatusSnapshot, error) {
	if deps.Store == nil || deps.Jobs == nil {
		return StatusSnapshot{}, errors.New("status dependencies are not bound")
	}
	facts, err := deps.Store.ListFacts()
	if err != nil {
		return StatusSnapshot{}, err
	}
	user, err := deps.Store.ReadUser()
	if err != nil {
		return StatusSnapshot{}, err
	}
	digests, err := deps.Store.ListDigests()
	if err != nil {
		return StatusSnapshot{}, err
	}
	stalePages, err := deps.Store.StalePages()
	if err != nil {
		return StatusSnapshot{}, err
	}
	all, err := deps.Jobs.Status()
	if err != nil {
		return StatusSnapshot{}, err
	}
	states := map[string]int{
		string(jobs.StatePending): 0, string(jobs.StateLeased): 0,
		string(jobs.StateApplied): 0, string(jobs.StateRetryWait): 0,
		string(jobs.StateConflict): 0, string(jobs.StateCancelled): 0,
	}
	privacyBlocked := 0
	for _, job := range all {
		states[string(job.State)]++
		if job.State == jobs.StateConflict && job.Error == jobs.PrivacyPolicyRequired {
			privacyBlocked++
		}
	}
	limits := deps.Store.Limits()
	return StatusSnapshot{
		Pending:          states[string(jobs.StatePending)] + states[string(jobs.StateRetryWait)],
		Conflicts:        states[string(jobs.StateConflict)],
		JobStates:        states,
		PrivacyBlocked:   privacyBlocked,
		Facts:            len(facts),
		UserBytes:        len(user),
		Digests:          len(digests),
		PagesNeedRefresh: stalePages,
		Limits: LimitsView{
			ProjectSoftBytes: limits.ProjectSoftBytes, UserInjectBytes: limits.UserInjectBytes,
			PagesInjectBytes: limits.PagesInjectBytes, MaxSearchResults: limits.MaxSearchResults,
			MaxDigests: limits.MaxDigests, DigestTTLDays: limits.DigestTTLDays,
		},
	}, nil
}
