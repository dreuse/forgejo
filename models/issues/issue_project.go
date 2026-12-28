// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issues

import (
	"context"
	"slices"

	"forgejo.org/models/db"
	org_model "forgejo.org/models/organization"
	project_model "forgejo.org/models/project"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/util"
)

// LoadProject loads the projects the issue was assigned to, and the first of them as issue.Project
func (issue *Issue) LoadProject(ctx context.Context) error {
	if issue.Projects != nil {
		return nil
	}
	return IssueList{issue}.LoadProjects(ctx)
}

// IsInProject needs the projects to be loaded
func (issue *Issue) IsInProject(projectID int64) bool {
	return slices.ContainsFunc(issue.Projects, func(project *project_model.Project) bool {
		return project.ID == projectID
	})
}

// ProjectColumnID returns the column of issue.Project
func (issue *Issue) ProjectColumnID(ctx context.Context) int64 {
	var ip project_model.ProjectIssue
	has, err := db.GetEngine(ctx).Where("issue_id=?", issue.ID).Asc("id").Get(&ip)
	if err != nil || !has {
		return 0
	}
	return ip.ProjectColumnID
}

// LoadIssuesFromColumn load issues assigned to this column
func LoadIssuesFromColumn(ctx context.Context, b *project_model.Column, doer *user_model.User, org *org_model.Organization, isClosed optional.Option[bool]) (IssueList, error) {
	issueOpts := &IssuesOptions{
		ProjectColumnID: b.ID,
		ProjectID:       b.ProjectID,
		SortType:        "project-column-sorting",
		IsClosed:        isClosed,
		AllPublic:       true,
	}
	if doer != nil {
		issueOpts.User = doer
		issueOpts.Org = org
	}

	issueList, err := Issues(ctx, issueOpts)
	if err != nil {
		return nil, err
	}

	if b.Default {
		issueOpts.ProjectColumnID = db.NoConditionID

		issues, err := Issues(ctx, issueOpts)
		if err != nil {
			return nil, err
		}
		issueList = append(issueList, issues...)
	}

	if err := issueList.LoadComments(ctx); err != nil {
		return nil, err
	}

	return issueList, nil
}

// LoadIssuesFromColumnList load issues assigned to the columns
func LoadIssuesFromColumnList(ctx context.Context, bs project_model.ColumnList, doer *user_model.User, org *org_model.Organization, isClosed optional.Option[bool]) (map[int64]IssueList, error) {
	issuesMap := make(map[int64]IssueList, len(bs))
	for i := range bs {
		il, err := LoadIssuesFromColumn(ctx, bs[i], doer, org, isClosed)
		if err != nil {
			return nil, err
		}
		issuesMap[bs[i].ID] = il
	}
	return issuesMap, nil
}

// IssueAssignOrRemoveProject adds the issue to a project and keeps its other projects.
// If projectIssue.ProjectID is 0, the issue is removed from all projects.
// If projectIssue.ProjectColumnID is 0, a new issue goes to the default
// column of the project and an existing one stays where it is.
func IssueAssignOrRemoveProject(
	ctx context.Context,
	issue *Issue,
	doer *user_model.User,
	projectIssue *project_model.ProjectIssue,
) error {
	if projectIssue.ProjectID == 0 {
		return RemoveIssueFromProjects(ctx, issue, doer)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := issue.LoadRepo(ctx); err != nil {
			return err
		}

		project, err := project_model.GetProjectByID(ctx, projectIssue.ProjectID)
		if err != nil {
			return err
		}
		if !project.CanBeAccessedByOwnerRepo(issue.Repo.OwnerID, issue.Repo) {
			return util.NewPermissionDeniedErrorf("issue %d can't be accessed by project %d", issue.ID, project.ID)
		}

		existing := new(project_model.ProjectIssue)
		has, err := db.GetEngine(ctx).Where("issue_id=? AND project_id=?", issue.ID, project.ID).Get(existing)
		if err != nil {
			return err
		}
		if has && (projectIssue.ProjectColumnID == 0 || projectIssue.ProjectColumnID == existing.ProjectColumnID) {
			*projectIssue = *existing
			return nil
		}

		if projectIssue.ProjectColumnID == 0 {
			column, err := project.GetDefaultColumn(ctx)
			if err != nil {
				return err
			}
			projectIssue.ProjectColumnID = column.ID
		}

		res := struct {
			MaxSorting int64
			IssueCount int64
		}{}
		if _, err := db.GetEngine(ctx).Select("max(sorting) as max_sorting, count(*) as issue_count").Table("project_issue").
			Where("project_id=?", projectIssue.ProjectID).
			And("project_board_id=?", projectIssue.ProjectColumnID).
			Get(&res); err != nil {
			return err
		}
		projectIssue.IssueID = issue.ID
		projectIssue.Sorting = util.Iif(res.IssueCount > 0, res.MaxSorting+1, 0)
		issue.Project, issue.Projects = nil, nil

		if has {
			projectIssue.ID = existing.ID
			_, err := db.GetEngine(ctx).ID(existing.ID).Cols("project_board_id", "sorting").Update(projectIssue)
			return err
		}
		if err := db.Insert(ctx, projectIssue); err != nil {
			return err
		}
		return createProjectComment(ctx, issue, doer, 0, project.ID)
	})
}

// RemoveIssueFromProjects removes the issue from the given projects, or from all of them if none is given.
func RemoveIssueFromProjects(ctx context.Context, issue *Issue, doer *user_model.User, projectIDs ...int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := issue.LoadRepo(ctx); err != nil {
			return err
		}

		sess := db.GetEngine(ctx).Where("issue_id=?", issue.ID)
		if len(projectIDs) > 0 {
			sess = sess.In("project_id", projectIDs)
		}
		var removed []*project_model.ProjectIssue
		if err := sess.Asc("id").Find(&removed); err != nil {
			return err
		}
		issue.Project, issue.Projects = nil, nil

		for _, projectIssue := range removed {
			if _, err := db.GetEngine(ctx).ID(projectIssue.ID).Delete(new(project_model.ProjectIssue)); err != nil {
				return err
			}
			if err := createProjectComment(ctx, issue, doer, projectIssue.ProjectID, 0); err != nil {
				return err
			}
		}
		return nil
	})
}

func createProjectComment(ctx context.Context, issue *Issue, doer *user_model.User, oldProjectID, projectID int64) error {
	_, err := CreateComment(ctx, &CreateCommentOptions{
		Type:         CommentTypeProject,
		Doer:         doer,
		Repo:         issue.Repo,
		Issue:        issue,
		OldProjectID: oldProjectID,
		ProjectID:    projectID,
	})
	return err
}

// NumIssuesInProjects returns the amount of issues assigned to one of the project
// in the list which the doer can access.
func NumIssuesInProjects(ctx context.Context, pl []*project_model.Project, doer *user_model.User, org *org_model.Organization, isClosed optional.Option[bool]) (map[int64]int, error) {
	numMap := make(map[int64]int, len(pl))
	for _, p := range pl {
		num, err := NumIssuesInProject(ctx, p, doer, org, isClosed)
		if err != nil {
			return nil, err
		}
		numMap[p.ID] = num
	}

	return numMap, nil
}

// NumIssuesInProject returns the amount of issues assigned to the project which
// the doer can access.
func NumIssuesInProject(ctx context.Context, p *project_model.Project, doer *user_model.User, org *org_model.Organization, isClosed optional.Option[bool]) (int, error) {
	opts := &IssuesOptions{
		ProjectID: p.ID,
		IsClosed:  isClosed,
		AllPublic: true,
	}
	if doer != nil {
		opts.User = doer
		opts.Org = org
	}
	num, err := CountIssues(ctx, opts)
	return int(num), err
}
