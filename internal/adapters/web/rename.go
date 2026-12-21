// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"net/http"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

func (s *Server) renameRepo(ctx context.Context, r *http.Request) (ActionResult, error) {
	name, err := domain.ParseRepoName(r.PathValue("repo"))
	if err != nil {
		return ActionResult{}, err
	}
	id, err := domain.ParseRepoID(r.PostForm.Get("repo_id"))
	if err != nil {
		return ActionResult{}, err
	}
	next, err := domain.ParseRepoName(r.PostForm.Get("new_name"))
	if err != nil {
		return ActionResult{}, err
	}
	repo, err := s.cfg.Repos.Update(ctx, principal(ctx), name, ports.UpdateRepoParams{NewName: &next, ExpectedID: id})
	if err != nil {
		return ActionResult{}, err
	}
	return ActionResult{Redirect: repoHref(repo.Name.String())}, nil
}
