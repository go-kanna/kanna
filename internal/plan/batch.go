package plan

import (
	"bytes"
	"context"
	"encoding/json"
	"go/build"
	"path/filepath"

	"github.com/go-kanna/internal/deps"
)

func ByTool(tasks []*Task) map[string][]*Task {
	tools := make(map[string][]*Task)
	for _, t := range tasks {
		tools[t.Tool] = append(tools[t.Tool], t)
	}
	return tools
}

// Batch has the tool of tasks, which is the same for all, run them in one
// process, each with extra before the arguments of its line and env in its
// environment. It returns only the runs that went through: any other, and all of
// a tool too old for deps.BatchFlag, has to run by itself to tell what is wrong.
func Batch(
	ctx context.Context, ctxt build.Context, tasks []*Task, extra []string, env ...string,
) map[*Task]deps.Outcome {
	if len(tasks) < 2 {
		return nil
	}
	runs := make([]deps.Run, len(tasks))
	for i, t := range tasks {
		runs[i] = deps.Run{Dir: filepath.Dir(t.At[0].File), Args: t.Words(extra...)[3:]}
	}
	in, err := json.Marshal(runs)
	if err != nil {
		return nil
	}

	cmd := tasks[0].At[0].Command(ctx, ctxt, []string{"go", "tool", tasks[0].Tool, deps.BatchFlag})
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = bytes.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var outcomes []deps.Outcome
	if err := json.Unmarshal(out, &outcomes); err != nil || len(outcomes) != len(tasks) {
		return nil
	}

	done := make(map[*Task]deps.Outcome)
	for i, o := range outcomes {
		if o.Code == 0 {
			done[tasks[i]] = o
		}
	}
	return done
}
