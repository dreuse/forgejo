// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"fmt"
	"slices"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	org_model "forgejo.org/models/organization"
	access_model "forgejo.org/models/perm/access"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/container"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

type ReviewRequestNotifier struct {
	Comment    *issues_model.Comment
	IsAdd      bool
	Reviewer   *user_model.User
	ReviewTeam *org_model.Team
}

func PullRequestCodeOwnersReview(ctx context.Context, issue *issues_model.Issue, pr *issues_model.PullRequest) ([]*ReviewRequestNotifier, error) {
	if pr.IsWorkInProgress(ctx) {
		return nil, nil
	}

	if err := pr.LoadHeadRepo(ctx); err != nil {
		return nil, err
	}

	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, err
	}

	if pr.BaseRepo.IsFork {
		return nil, nil
	}

	changedFiles, err := changedFileRules(ctx, pr)
	if err != nil {
		return nil, err
	}

	uniqUsers := make(map[int64]*user_model.User)
	uniqTeams := make(map[string]*org_model.Team)
	for _, rules := range changedFiles {
		for _, rule := range rules {
			for _, u := range rule.Users {
				uniqUsers[u.ID] = u
			}
			for _, t := range rule.Teams {
				uniqTeams[fmt.Sprintf("%d/%d", t.OrgID, t.ID)] = t
			}
		}
	}

	notifiers := make([]*ReviewRequestNotifier, 0, len(uniqUsers)+len(uniqTeams))

	if err := issue.LoadPoster(ctx); err != nil {
		return nil, err
	}

	for _, u := range uniqUsers {
		permission, err := access_model.GetUserRepoPermission(ctx, issue.Repo, u)
		if err != nil {
			return nil, fmt.Errorf("GetUserRepoPermission: %w", err)
		}
		if u.ID != issue.Poster.ID && !u.IsOrganization() && permission.CanRead(unit.TypePullRequests) {
			if asked, err := hasReviewedOrBeenAsked(ctx, issue, u.ID, 0); err != nil {
				return nil, err
			} else if asked {
				continue
			}
			comment, err := issues_model.AddReviewRequest(ctx, issue, u, issue.Poster)
			if err != nil {
				log.Warn("Failed add assignee user: %s to PR review: %s#%d, error: %s", u.Name, pr.BaseRepo.Name, pr.ID, err)
				return nil, err
			}
			if comment == nil {
				continue
			}
			notifiers = append(notifiers, &ReviewRequestNotifier{
				Comment:  comment,
				IsAdd:    true,
				Reviewer: u,
			})
		}
	}
	for _, t := range uniqTeams {
		if asked, err := hasReviewedOrBeenAsked(ctx, issue, 0, t.ID); err != nil {
			return nil, err
		} else if asked {
			continue
		}
		comment, err := issues_model.AddTeamReviewRequest(ctx, issue, t, issue.Poster)
		if err != nil {
			log.Warn("Failed add assignee team: %s to PR review: %s#%d, error: %s", t.Name, pr.BaseRepo.Name, pr.ID, err)
			return nil, err
		}
		if comment == nil {
			continue
		}
		notifiers = append(notifiers, &ReviewRequestNotifier{
			Comment:    comment,
			IsAdd:      true,
			ReviewTeam: t,
		})
	}

	return notifiers, nil
}

func hasReviewedOrBeenAsked(ctx context.Context, issue *issues_model.Issue, userID, teamID int64) (bool, error) {
	asked, err := db.GetEngine(ctx).
		Where("issue_id = ? AND type = ? AND assignee_id = ? AND assignee_team_id = ?", issue.ID, issues_model.CommentTypeReviewRequest, userID, teamID).
		Exist(new(issues_model.Comment))
	if asked || err != nil || userID == 0 {
		return asked, err
	}
	return db.GetEngine(ctx).
		Where("issue_id = ? AND reviewer_id = ?", issue.ID, userID).
		In("type", issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject).
		Exist(new(issues_model.Review))
}

func changedFileRules(ctx context.Context, pr *issues_model.PullRequest) ([][]*issues_model.CodeOwnerRule, error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, err
	}

	repo, err := gitrepo.OpenRepository(ctx, pr.BaseRepo)
	if err != nil {
		return nil, err
	}
	defer repo.Close()

	commit, err := repo.GetBranchCommit(pr.BaseBranch)
	if err != nil {
		return nil, err
	}

	owners, err := loadCodeOwners(ctx, commit)
	if owners == nil || err != nil {
		return nil, err
	}

	mergeBase, err := repo.GetMergeBaseSimple(git.BranchPrefix+pr.BaseBranch, pr.GetGitRefName())
	if err != nil {
		return nil, err
	}

	// https://github.com/go-gitea/gitea/issues/29763, we need to get the files changed
	// between the merge base and the head commit but not the base branch and the head commit
	changedFiles, err := repo.GetFilesChangedBetween(mergeBase, pr.GetGitRefName())
	if err != nil {
		return nil, err
	}

	rules := make([][]*issues_model.CodeOwnerRule, 0, len(changedFiles))
	for _, file := range changedFiles {
		rules = append(rules, owners.RulesFor(file))
	}
	return rules, nil
}

func loadCodeOwners(ctx context.Context, commit *git.Commit) (*issues_model.CodeOwners, error) {
	for _, file := range issues_model.CodeOwnersFiles {
		blob, err := commit.GetBlobByPath(file)
		if git.IsErrNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		rc, size, err := blob.NewTruncatedReader(setting.UI.MaxDisplayFileSize)
		if err != nil {
			return nil, err
		}
		owners, _, err := issues_model.GetCodeOwnersFromReader(ctx, rc, file, size > setting.UI.MaxDisplayFileSize)
		return owners, err
	}
	return nil, nil
}

// MergeBlockedByReviewRequests blocks the merge while a changed file has no approval from one of its
// code owners, or while an official reviewer who is not a code owner still has to answer.
func MergeBlockedByReviewRequests(ctx context.Context, protectBranch *git_model.ProtectedBranch, pr *issues_model.PullRequest) bool {
	if !protectBranch.BlockOnOfficialReviewRequests || pr.HasMerged {
		return false
	}
	missing, err := isMissingReview(ctx, protectBranch, pr)
	if err != nil {
		log.Error("MergeBlockedByReviewRequests: %v", err)
		return true
	}
	return missing
}

func isMissingReview(ctx context.Context, protectBranch *git_model.ProtectedBranch, pr *issues_model.PullRequest) (bool, error) {
	if err := pr.LoadIssue(ctx); err != nil {
		return false, err
	}
	changedFiles, err := changedFileRules(ctx, pr)
	if err != nil {
		return false, err
	}

	if changedFiles != nil {
		if outdated, err := isHeadOutdated(ctx, pr); outdated || err != nil {
			return true, err
		}
	}

	var reviews []*issues_model.Review
	if err := db.GetEngine(ctx).
		Where("issue_id = ?", pr.IssueID).
		In("type", issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject, issues_model.ReviewTypeRequest).
		Asc("id").
		Find(&reviews); err != nil {
		return false, err
	}

	latest := make(map[int64]*issues_model.Review)
	for _, review := range reviews {
		if review.OriginalAuthorID == 0 {
			latest[review.ReviewerID] = review
		}
	}
	approvers := make(container.Set[int64])
	for id, review := range latest {
		if review.Type == issues_model.ReviewTypeApprove && !review.Dismissed && !(review.Stale && protectBranch.IgnoreStaleApprovals) {
			approvers.Add(id)
		}
	}

	ownerUsers, ownerTeams := make(container.Set[int64]), make(container.Set[int64])
	reviewersOf := make(map[*issues_model.CodeOwnerRule]container.Set[int64])
	for _, rules := range changedFiles {
		hasReviewer, approved := false, false
		for _, rule := range rules {
			reviewers, ok := reviewersOf[rule]
			if !ok {
				if reviewers, err = codeOwnerReviewers(ctx, rule, pr); err != nil {
					return false, err
				}
				reviewersOf[rule] = reviewers
				for _, user := range rule.Users {
					ownerUsers.Add(user.ID)
				}
				for _, team := range rule.Teams {
					ownerTeams.Add(team.ID)
				}
			}
			for id := range reviewers {
				hasReviewer = true
				approved = approved || approvers.Contains(id)
			}
		}
		if hasReviewer && !approved {
			return true, nil
		}
	}

	for _, review := range reviews {
		if review.Type == issues_model.ReviewTypeRequest && review.Official && !ownerUsers.Contains(review.ReviewerID) && !ownerTeams.Contains(review.ReviewerTeamID) {
			return true, nil
		}
	}
	return false, nil
}

func isHeadOutdated(ctx context.Context, pr *issues_model.PullRequest) (bool, error) {
	if pr.Flow != issues_model.PullRequestFlowGithub {
		return false, nil
	}
	if err := pr.LoadHeadRepo(ctx); err != nil {
		return false, err
	}
	if pr.HeadRepo == nil {
		return true, nil
	}
	checked, err := git.GetFullCommitID(ctx, pr.BaseRepo.RepoPath(), pr.GetGitRefName())
	if err != nil {
		return false, err
	}
	merged, err := git.GetFullCommitID(ctx, pr.HeadRepo.RepoPath(), git.BranchPrefix+pr.HeadBranch)
	return checked != merged, err
}

func codeOwnerReviewers(ctx context.Context, rule *issues_model.CodeOwnerRule, pr *issues_model.PullRequest) (container.Set[int64], error) {
	users := slices.Clone(rule.Users)
	for _, team := range rule.Teams {
		if err := team.LoadMembers(ctx); err != nil {
			return nil, err
		}
		users = append(users, team.Members...)
	}

	reviewers := make(container.Set[int64])
	for _, user := range users {
		if user.ID == pr.Issue.PosterID || user.IsOrganization() || !user.IsActive || user.ProhibitLogin {
			continue
		}
		permission, err := access_model.GetUserRepoPermission(ctx, pr.BaseRepo, user)
		if err != nil {
			return nil, err
		}
		if permission.CanWrite(unit.TypeCode) && permission.CanRead(unit.TypePullRequests) {
			reviewers.Add(user.ID)
		}
	}
	return reviewers, nil
}
