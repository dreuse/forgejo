// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"testing"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	issue_indexer "forgejo.org/modules/indexer/issues"
	issues_db "forgejo.org/modules/indexer/issues/db"
	"forgejo.org/modules/setting"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssueSearchIgnoresAccents(t *testing.T) {
	if !setting.Database.Type.IsPostgreSQL() {
		t.Skip("only PostgreSQL ignores accents")
	}
	defer tests.PrepareTestEnv(t)()

	for id, title := range map[int64]string{1: "Cálculo de RESCISÃO [50%]", 2: "calculo de rescisao [50%]", 3: "rescisao 50x"} {
		_, err := db.GetEngine(db.DefaultContext).ID(id).Cols("name").Update(&issues_model.Issue{Title: title})
		require.NoError(t, err)
		unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: id, Title: title})
	}

	for _, keyword := range []string{"calculo", `"de rescisao"`, "calculo rescisão", "RESCISÃO cálculo", "rescisao [50%]"} {
		opts := &issue_indexer.SearchOptions{}
		require.NoError(t, opts.WithKeyword(db.DefaultContext, keyword))
		result, err := issues_db.NewIndexer().Search(db.DefaultContext, opts)
		require.NoError(t, err)
		var ids []int64
		for _, hit := range result.Hits {
			ids = append(ids, hit.ID)
		}
		assert.ElementsMatch(t, []int64{1, 2}, ids, keyword)
	}
}
