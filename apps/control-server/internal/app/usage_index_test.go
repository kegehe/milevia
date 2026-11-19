package app

import (
	"context"
	"strings"
	"testing"
)

func TestRunUsageIndexesMigrateExistingRows(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	// 模拟已有运行记录的旧库，再运行幂等迁移。
	for _, query := range []string{
		`drop index runs_conversation_completed`,
		`insert into projects(id,name,path,runner,git_branch,claude_ready,created_at) values('usage-index-project','Index','/usage-index','local','main',1,current_timestamp)`,
		`insert into conversations(id,project_id,claude_session_id,status,created_at) values('usage-index-conversation','usage-index-project','usage-index-session','idle',current_timestamp)`,
		`insert into runs(id,conversation_id,status,created_at,completed_at) values('usage-index-run','usage-index-conversation','completed',current_timestamp,current_timestamp)`,
	} {
		if _, err := s.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.migrateRunWorkspaceColumns(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		`select count(*),coalesce(sum(agent_turns),0) from runs r left join run_usage u on u.run_id=r.id where r.conversation_id=?`,
		`select id,status,created_at,completed_at from runs where conversation_id=? and status in ('completed','failed','stopped') order by completed_at desc limit 1`,
	} {
		rows, err := s.db.QueryContext(ctx, "explain query plan "+query, "usage-index-conversation")
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(plan, "\n")
		if !strings.Contains(joined, "runs_conversation_completed") || strings.Contains(joined, "TEMP B-TREE") {
			t.Fatalf("usage query must use conversation index without temporary sort:\n%s", joined)
		}
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `select count(*) from runs where id='usage-index-run'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("migration must preserve existing runs: count=%d err=%v", count, err)
	}
}
