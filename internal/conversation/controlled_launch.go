package conversation

import "github.com/koltsovdev/pandbox/internal/agents"

func (r *runner) prepareControlledStart(a *Participant) {
	turn := r.conv.ControlledTurn
	if !r.conv.ServiceControlled || turn == nil {
		return
	}
	data := a.PendingStart.Data
	data["instructions"] = forRecord.instructions(turn.Instructions)
	settings := data["settings"].(map[string]any)
	settings["working_dir"] = turn.WorkingDir
	if a.Spec.Kind == agents.Claude {
		a.StartArgv = append(a.StartArgv, "--safe-mode", "--append-system-prompt", forProcess.instructions(turn.Instructions))
		args := settings["argv"].([]string)
		settings["argv"] = append(args, "--safe-mode", "--append-system-prompt", forRecord.instructions(turn.Instructions))
	} else {
		thread := settings["thread_request"].(map[string]any)
		applyControlledThreadParams(turn, thread["params"].(map[string]any), forRecord)
	}
}

func applyControlledThreadParams(turn *ControlledTurn, params map[string]any, view startView) {
	if turn == nil {
		return
	}
	params["cwd"] = turn.WorkingDir
	params["developerInstructions"] = view.instructions(turn.Instructions)
	params["config"].(map[string]any)["project_doc_max_bytes"] = 0
}
