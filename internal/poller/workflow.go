package poller

import (
	"context"
	"fmt"
	"net/url"

	"zino-ci/internal/logger"
)

type workflowRun struct {
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	Event      string `json:"event"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// workflowReady preserves build-before-deploy ordering for repos that publish
// images in Actions. Pending or failed runs never advance the branch cursor or
// ETag, so a successful rerun of the same SHA can unblock deployment.
func (p *Poller) workflowReady(ctx context.Context, token string, target pollTarget, head string) (bool, error) {
	query := url.Values{
		"branch": {target.ref}, "event": {"push"}, "head_sha": {head}, "per_page": {"1"},
	}
	endpoint := p.apiBase + "/repos/" + url.PathEscape(target.repo.Owner) + "/" + url.PathEscape(target.repo.Name) +
		"/actions/workflows/" + url.PathEscape(target.repo.PollWorkflow) + "/runs?" + query.Encode()
	var body struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	if _, _, err := p.getJSON(ctx, token, endpoint, nil, &body); err != nil {
		return false, fmt.Errorf("get workflow %s: %w", target.repo.PollWorkflow, err)
	}
	if len(body.Runs) == 0 || body.Runs[0].Status != "completed" {
		logger.Log.DebugContext(ctx, "github_poll_waiting_for_workflow", "repo", target.repo.Name, "ref", target.ref, "git_after", head, "workflow", target.repo.PollWorkflow)
		return false, nil
	}
	run := body.Runs[0]
	if run.HeadSHA != head || run.HeadBranch != target.ref || run.Event != "push" {
		return false, fmt.Errorf("workflow %s did not match the requested commit, branch and push event", target.repo.PollWorkflow)
	}
	if run.Conclusion != "success" {
		return false, fmt.Errorf("workflow %s at %s concluded %q; refusing deployment", target.repo.PollWorkflow, short(head), run.Conclusion)
	}
	return true, nil
}
