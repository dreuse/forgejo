// Copyright 2024 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"forgejo.org/models"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	repo_module "forgejo.org/modules/repository"
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func CodeOwnerTestCommon(t *testing.T, u *url.URL, codeownerTest CodeownerTest) {
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	// Create the repo.
	repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
		Name: codeownerTest.Name,
		Files: forgery.MapFS{
			codeownerTest.Path: forgery.MapFile("README.md @user5\ntest-file @user4"),
		},
	})
	forgery.EnableRepoUnit(t, repo, unit_model.TypePullRequests, nil)

	dstPath := t.TempDir()
	r := fmt.Sprintf("%suser2/%s.git", u.String(), repo.Name)
	cloneURL, _ := url.Parse(r)
	cloneURL.User = url.UserPassword("user2", userPassword)
	require.NoError(t, git.CloneWithArgs(t.Context(), nil, cloneURL.String(), dstPath, git.CloneRepoOptions{}))
	doGitSetRemoteURL(dstPath, "origin", cloneURL)(t)

	t.Run("Normal", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		err := os.WriteFile(path.Join(dstPath, "README.md"), []byte("## test content"), 0o666)
		require.NoError(t, err)

		err = git.AddChanges(dstPath, true)
		require.NoError(t, err)

		err = git.CommitChanges(dstPath, git.CommitChangesOptions{
			Committer: &git.Signature{
				Email: "user2@example.com",
				Name:  "user2",
				When:  time.Now(),
			},
			Author: &git.Signature{
				Email: "user2@example.com",
				Name:  "user2",
				When:  time.Now(),
			},
			Message: "Add README.",
		})
		require.NoError(t, err)

		err = git.NewCommand(git.DefaultContext, "push", "origin", "HEAD:refs/for/main", "-o", "topic=codeowner-normal").Run(&git.RunOpts{Dir: dstPath})
		require.NoError(t, err)

		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: "user2/codeowner-normal"})
		unittest.AssertExistsIf(t, true, &issues_model.Review{IssueID: pr.IssueID, Type: issues_model.ReviewTypeRequest, ReviewerID: 5})
	})

	t.Run("Forked repository", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		session := loginUser(t, "user1")
		testRepoFork(t, session, user2.Name, repo.Name, "user1", codeownerTest.Name)

		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerName: "user1", Name: codeownerTest.Name})

		r := fmt.Sprintf("%suser1/%s.git", u.String(), codeownerTest.Name)
		remoteURL, _ := url.Parse(r)
		remoteURL.User = url.UserPassword("user2", userPassword)
		doGitAddRemote(dstPath, "forked", remoteURL)(t)

		err := git.NewCommand(git.DefaultContext, "push", "forked", "HEAD:refs/for/main", "-o", "topic=codeowner-forked").Run(&git.RunOpts{Dir: dstPath})
		require.NoError(t, err)

		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: "user2/codeowner-forked"})
		unittest.AssertExistsIf(t, false, &issues_model.Review{IssueID: pr.IssueID, Type: issues_model.ReviewTypeRequest, ReviewerID: 5})
	})

	t.Run("Out of date", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		// Push the changes made from the previous subtest.
		require.NoError(t, git.NewCommand(git.DefaultContext, "push", "origin").Run(&git.RunOpts{Dir: dstPath}))

		// Reset the tree to the previous commit.
		require.NoError(t, git.NewCommand(git.DefaultContext, "reset", "--hard", "HEAD~1").Run(&git.RunOpts{Dir: dstPath}))

		err := os.WriteFile(path.Join(dstPath, "test-file"), []byte("## test content"), 0o666)
		require.NoError(t, err)

		err = git.AddChanges(dstPath, true)
		require.NoError(t, err)

		err = git.CommitChanges(dstPath, git.CommitChangesOptions{
			Committer: &git.Signature{
				Email: "user2@example.com",
				Name:  "user2",
				When:  time.Now(),
			},
			Author: &git.Signature{
				Email: "user2@example.com",
				Name:  "user2",
				When:  time.Now(),
			},
			Message: "Add test-file.",
		})
		require.NoError(t, err)

		err = git.NewCommand(git.DefaultContext, "push", "origin", "HEAD:refs/for/main", "-o", "topic=codeowner-out-of-date").Run(&git.RunOpts{Dir: dstPath})
		require.NoError(t, err)

		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: "user2/codeowner-out-of-date"})
		unittest.AssertExistsIf(t, true, &issues_model.Review{IssueID: pr.IssueID, Type: issues_model.ReviewTypeRequest, ReviewerID: 4})
		unittest.AssertExistsIf(t, false, &issues_model.Review{IssueID: pr.IssueID, Type: issues_model.ReviewTypeRequest, ReviewerID: 5})
	})
	t.Run("From a forked repository", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		session := loginUser(t, "user1")

		r := fmt.Sprintf("%suser1/%s.git", u.String(), codeownerTest.Name)
		remoteURL, _ := url.Parse(r)
		remoteURL.User = url.UserPassword("user1", userPassword)
		doGitAddRemote(dstPath, "forked-2", remoteURL)(t)

		err := git.NewCommand(git.DefaultContext, "push", "forked-2", "HEAD:branch").Run(&git.RunOpts{Dir: dstPath})
		require.NoError(t, err)

		req := NewRequestWithValues(t, "POST", repo.FullName()+"/compare/main...user1/"+codeownerTest.Name+":branch", map[string]string{
			"title": "pull request",
		})
		session.MakeRequest(t, req, http.StatusOK)

		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: "branch"})
		unittest.AssertExistsIf(t, true, &issues_model.Review{IssueID: pr.IssueID, Type: issues_model.ReviewTypeRequest, ReviewerID: 4})
	})

	t.Run("Codeowner user with no permission", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		// Make repository private, only user2 (owner of repository) has now access to this repository.
		repo.IsPrivate = true
		_, err := db.GetEngine(db.DefaultContext).Cols("is_private").Update(repo)
		require.NoError(t, err)

		err = os.WriteFile(path.Join(dstPath, "README.md"), []byte("## very sensitive info"), 0o666)
		require.NoError(t, err)

		err = git.AddChanges(dstPath, true)
		require.NoError(t, err)

		err = git.CommitChanges(dstPath, git.CommitChangesOptions{
			Committer: &git.Signature{
				Email: "user2@example.com",
				Name:  "user2",
				When:  time.Now(),
			},
			Author: &git.Signature{
				Email: "user2@example.com",
				Name:  "user2",
				When:  time.Now(),
			},
			Message: "Add secrets to the README.",
		})
		require.NoError(t, err)

		err = git.NewCommand(git.DefaultContext, "push", "origin", "HEAD:refs/for/main", "-o", "topic=codeowner-private").Run(&git.RunOpts{Dir: dstPath})
		require.NoError(t, err)

		// In CODEOWNERS file the codeowner for README.md is user5, but does not have access to this private repository.
		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: "user2/codeowner-private"})
		unittest.AssertExistsIf(t, false, &issues_model.Review{IssueID: pr.IssueID, Type: issues_model.ReviewTypeRequest, ReviewerID: 5})
	})
}

type CodeownerTest struct {
	Name string
	Path string
}

func TestCodeOwner(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		tests := []CodeownerTest{
			{Name: "root", Path: "CODEOWNERS"},
			{Name: "docs", Path: "docs/CODEOWNERS"},
			{Name: "gitea", Path: ".gitea/CODEOWNERS"},
			{Name: "forgejo", Path: ".forgejo/CODEOWNERS"},
			{Name: "github", Path: ".github/CODEOWNERS"},
		}
		for _, test := range tests {
			CodeOwnerTestCommon(t, u, test)
		}
	})
}

func TestCodeOwnerApproval(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		ctx := db.DefaultContext
		user := func(id int64) *user_model.User {
			return unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: id})
		}
		repo := forgery.CreateRepository(t, user(2), &forgery.CreateRepositoryOptions{
			Files: forgery.MapFS{
				"README.md":          forgery.MapFile("readme"),
				"docs/guide.md":      forgery.MapFile("guide"),
				"free.txt":           forgery.MapFile("free"),
				".github/CODEOWNERS": forgery.MapFile("README.md @user4 @user5\n/docs/ @user8\nfree.txt @nobody-has-this-name\n"),
			},
		})
		forgery.EnableRepoUnit(t, repo, unit_model.TypePullRequests, &repo_model.PullRequestsConfig{AllowMerge: true})
		for _, id := range []int64{4, 5, 8, 10} {
			require.NoError(t, repo_module.AddCollaborator(ctx, repo, user(id)))
		}
		require.NoError(t, git_model.UpdateProtectBranch(ctx, repo, &git_model.ProtectedBranch{
			RepoID:                        repo.ID,
			RuleName:                      repo.DefaultBranch,
			BlockOnOfficialReviewRequests: true,
		}, git_model.WhitelistOptions{}))

		change := func(author int64, from, to string, files ...string) {
			commitID, err := gitrepo.GetBranchCommitID(ctx, repo, from)
			require.NoError(t, err)
			opts := &files_service.ChangeRepoFilesOptions{LastCommitID: commitID, OldBranch: from, NewBranch: to}
			for _, file := range files {
				opts.Files = append(opts.Files, &files_service.ChangeRepoFile{
					Operation: "update", TreePath: file, ContentReader: strings.NewReader("changed in " + to),
				})
			}
			_, err = files_service.ChangeRepoFiles(ctx, repo, user(author), opts)
			require.NoError(t, err)
		}
		open := func(author int64, branch string, files ...string) *issues_model.PullRequest {
			change(author, repo.DefaultBranch, branch, files...)
			testPullCreateDirectly(t, loginUser(t, user(author).Name), repo.OwnerName, repo.Name, repo.DefaultBranch, "", "", branch, branch)
			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: branch})
			require.NoError(t, pr.LoadIssue(ctx))
			require.NoError(t, pr.Issue.LoadRepo(ctx))
			return pr
		}
		assertBlocked := func(pr *issues_model.PullRequest, blocked bool, reason string) {
			t.Helper()
			_, err := pull_service.CheckPullBranchProtections(ctx, pr, true)
			assert.Equal(t, blocked, models.IsErrDisallowedToMerge(err), reason)
		}
		approve := func(pr *issues_model.PullRequest, id int64) *issues_model.Review {
			review, _, err := issues_model.SubmitReview(ctx, user(id), pr.Issue, issues_model.ReviewTypeApprove, "", "", false, nil)
			require.NoError(t, err)
			return review
		}

		ownPath := open(8, "own-path", "docs/guide.md")
		assertBlocked(ownPath, false, "the only owner is the author")

		pr := open(2, "two-paths", "README.md", "docs/guide.md")
		assertBlocked(pr, true, "nobody approved")
		approve(pr, 10)
		assertBlocked(pr, true, "only someone who owns nothing approved")
		readme := approve(pr, 5)
		assertBlocked(pr, true, "docs has no approval")
		approve(pr, 8)
		assertBlocked(pr, false, "one owner of each path approved")

		_, err := issues_model.AddReviewRequest(ctx, pr.Issue, user(10), user(2))
		require.NoError(t, err)
		assertBlocked(pr, true, "a requested reviewer who owns nothing has not answered")
		approve(pr, 10)
		assertBlocked(pr, false, "the requested reviewer approved")

		require.NoError(t, issues_model.DismissReview(ctx, readme, true))
		assertBlocked(pr, true, "the approval was dismissed")

		rule, err := git_model.GetFirstMatchProtectedBranchRule(ctx, repo.ID, repo.DefaultBranch)
		require.NoError(t, err)
		rule.EnableApprovalsWhitelist = true
		require.NoError(t, git_model.UpdateProtectBranch(ctx, repo, rule, git_model.WhitelistOptions{ApprovalsUserIDs: []int64{10}}))
		approve(pr, 5)
		assertBlocked(pr, false, "the approval of an owner counts without being on the approvers list")

		require.NoError(t, git.NewCommand(ctx, "update-ref").AddDynamicArguments(pr.GetGitRefName(), repo.DefaultBranch).Run(&git.RunOpts{Dir: repo.RepoPath()}))
		assertBlocked(pr, true, "the branch has commits that were not checked")
		baseGitRepo, err := gitrepo.OpenRepository(ctx, repo)
		require.NoError(t, err)
		defer baseGitRepo.Close()
		err = pull_service.Merge(ctx, pr, user(2), baseGitRepo, repo_model.MergeStyleMerge, "", "merge", false)
		assert.True(t, models.IsErrSHADoesNotMatch(err), "a merge never takes commits that were not checked: %v", err)

		change(2, "own-path", "own-path", "README.md")
		assert.Eventually(t, func() bool {
			return unittest.GetCount(t, &issues_model.Review{IssueID: ownPath.IssueID, Type: issues_model.ReviewTypeRequest}) == 2
		}, 20*time.Second, 100*time.Millisecond, "the new owners are asked")
		assertBlocked(ownPath, true, "a later push touched a path of other owners")

		assertBlocked(open(2, "unknown-owner", "free.txt"), false, "the owner does not exist")
	})
}
