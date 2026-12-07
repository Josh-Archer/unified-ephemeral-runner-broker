package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// NewBranchVerifier exposes only protected-main metadata to the webhook admission path.
// Each configured repository has its own short-lived, contents-read installation token.
func NewBranchVerifier(reader SecretReader, secret string, repositories []string) (func(context.Context, string, string) (WorkflowBranch, error), error) {
	if strings.TrimSpace(secret) == "" || len(repositories) == 0 {
		return nil, errors.New("branchVerifier needs a secretRef and repositories")
	}
	clients := make(map[string]*Client, len(repositories))
	for _, repo := range repositories {
		if _, err := repositoryPath(repo); err != nil {
			return nil, err
		}
		if strings.TrimSpace(repo) != repo {
			return nil, fmt.Errorf("invalid branch verifier repository %q", repo)
		}
		_, name, _ := strings.Cut(repo, "/")
		src := AuthFromSecret(reader, secret, githubAppAuthMode, "", "")
		src.branchRepository = name
		clients[strings.ToLower(repo)] = NewClientWithSource(src, nil)
	}
	return func(ctx context.Context, repo, branch string) (WorkflowBranch, error) {
		client := clients[strings.ToLower(repo)]
		if client == nil || branch != "main" {
			return WorkflowBranch{}, errors.New("branch verifier only reads main in an allowed repository")
		}
		return client.GetWorkflowBranch(ctx, repo, branch)
	}, nil
}
