package mcpschema

// CodeReadTool returns the canonical MCP tool definition for code_read.
func CodeReadTool() map[string]any {
	return map[string]any{
		"name":        "code_read",
		"description": "Read-only Goja JS (always use fs.*). Use fs.grepMany for multi-pattern search; for files >8KB use fs.symbols/fs.readFn/fs.readLines/fs.readSmart (parallel code_read for multiple <=8KB files).",
		"inputSchema": CodeReadInputSchema(),
	}
}

// CodeExecTool returns the canonical MCP tool definition for code_exec.
func CodeExecTool() map[string]any {
	return map[string]any{
		"name":        "code_exec",
		"description": "Goja JS with atomic cross-file edits (declarative edits[], files[], fs.edit/replaceAll/editLines/write/append) and shell.",
		"inputSchema": CodeExecInputSchema(),
	}
}

// CodeReadInputSchema returns the canonical JSON Schema for code_read arguments.
func CodeReadInputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"code": map[string]any{
				"type":        "string",
				"description": "JS (omit with outputId). Return objects directly (avoid JSON.stringify null,2). print, log, console.*, preview, vars, out.{limit,used,remaining,truncated}, session.{id,persistent,evalCount,vars,info}, fs.{glob,list,exists,stat,read,readLines(p,s?,e?)->string,readMany(paths,opts?)->[{path,exists,text,lines,truncated}],json,readSmart,symbols,readFn,readFnAt,grep(re,globOrDir?,opts?)->[{file,line,text}],grepMany(pats,glob?,opts?)->[{pattern,count,hits:[{file,line,text}]}],grepFn,findSymbol,callers} (use **/*.ext for recursive globs; opts.paths accepts string[]), git.{status,diff(stat|{path,paths,rev,base,head,staged}),log,show}, zip.{list,read,grep}, net.fetch (opt-in GET/HEAD).",
			},
			"vars":           map[string]any{"type": "object", "description": "JSON values exposed as vars.*."},
			"cwd":            map[string]any{"type": "string", "description": "Workspace root (sticky per sessionId; required otherwise unless -cwd)."},
			"sessionId":      map[string]any{"type": "string", "description": "Persistent VM ID (top-level let/const/class are rebindable across turns)."},
			"resetSession":   map[string]any{"type": "boolean", "description": "Reset session VM."},
			"timeoutMs":      map[string]any{"type": "integer", "minimum": 1, "maximum": 300000, "description": "Default 15000, max 300000."},
			"maxOutputBytes": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000, "description": "Default 9600, max 10000."},
			"outputId":       map[string]any{"type": "string", "description": "Cached output chunk ID."},
			"outputOffset":   map[string]any{"type": "integer", "minimum": 0, "description": "Byte offset for outputId."},
		},
	}
}

// CodeExecInputSchema returns the canonical JSON Schema for code_exec arguments.
func CodeExecInputSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"code": map[string]any{
				"type":        "string",
				"description": "JS (omit with outputId, files, or edits). Read APIs + vars, files, fs.{edit,replaceAll(pathOrPaths,old,new,{wholeWord?}),editLines,write,append,commit,revert}, net.fetch (opt-in), $, sh.{$,quote,tmpFile,tmpDir,run(cmd,opts?),check(cmd,optsOrRe?),parallel,checkAll,spawn,jobs,wait,kill}. Auto-commits before sh.*; print every sh.check .ok/.code.",
			},
			"vars": map[string]any{"type": "object", "description": "JSON values exposed as vars.*."},
			"edits": map[string]any{
				"type":        "array",
				"description": "Atomic edits [{path,target,replacement,...}] or [{path,startLine,endLine,replacement,...}]. No JS escaping.",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"path":            map[string]any{"type": "string"},
						"target":          map[string]any{"type": "string", "description": "Exact match (aliases: old, find)."},
						"old":             map[string]any{"type": "string", "description": "Alias for target."},
						"find":            map[string]any{"type": "string", "description": "Alias for target."},
						"replacement":     map[string]any{"type": "string", "description": "Aliases: new, replace."},
						"new":             map[string]any{"type": "string", "description": "Alias for replacement."},
						"replace":         map[string]any{"type": "string", "description": "Alias for replacement."},
						"replaceAll":      map[string]any{"type": "boolean", "description": "Alias: all."},
						"all":             map[string]any{"type": "boolean", "description": "Alias for replaceAll."},
						"wholeWord":       map[string]any{"type": "boolean"},
						"optional":        map[string]any{"type": "boolean"},
						"soft":            map[string]any{"type": "boolean"},
						"expectCount":     map[string]any{"type": "integer", "minimum": 0},
						"maxReplacements": map[string]any{"type": "integer", "minimum": 0},
						"startLine":       map[string]any{"type": "integer", "minimum": 1},
						"endLine":         map[string]any{"type": "integer", "minimum": 1},
						"expectStart":     map[string]any{"type": "string"},
						"expectEnd":       map[string]any{"type": "string"},
					},
					"required": []string{"path"},
				},
			},
			"files": map[string]any{
				"type":        "array",
				"description": "Staged raw files [{path,content}] (preferred over JS template literals for Go/backtick/multiline files; avoids JSON escaping traps).",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"path":    map[string]any{"type": "string", "description": "Workspace-relative file path."},
						"content": map[string]any{"type": "string", "description": "Verbatim raw file text."},
					},
					"required": []string{"path", "content"},
				},
			},
			"cwd":            map[string]any{"type": "string", "description": "Workspace root (sticky per sessionId; required otherwise unless -cwd)."},
			"sessionId":      map[string]any{"type": "string", "description": "Persistent VM ID (top-level let/const/class are rebindable across turns)."},
			"resetSession":   map[string]any{"type": "boolean", "description": "Reset session VM."},
			"dryRun":         map[string]any{"type": "boolean", "description": "Preview diffs; disables shell."},
			"atomic":         map[string]any{"type": "boolean", "description": "Rollback on error (default true)."},
			"diffMode":       map[string]any{"type": "string", "enum": []string{"auto", "stat", "compact", "full", "none"}, "description": "Default stat (dryRun: compact)."},
			"allowShell":     map[string]any{"type": "boolean", "description": "Allow sh.* (default true)."},
			"timeoutMs":      map[string]any{"type": "integer", "minimum": 1, "maximum": 300000, "description": "Default 90000, max 300000."},
			"maxOutputBytes": map[string]any{"type": "integer", "minimum": 1, "maximum": 10000, "description": "Default 9600, max 10000."},
			"outputId":       map[string]any{"type": "string", "description": "Cached output chunk ID."},
			"outputOffset":   map[string]any{"type": "integer", "minimum": 0, "description": "Byte offset for outputId."},
		},
	}
}

// BenchCodeReadInputSchema derives the bench_code_read schema from CodeReadInputSchema
// by removing cwd (workspace containment) and adding required runId.
func BenchCodeReadInputSchema() map[string]any {
	return deriveBenchInputSchema(CodeReadInputSchema())
}

// BenchCodeExecInputSchema derives the bench_code_exec schema from CodeExecInputSchema
// by removing cwd (workspace containment) and adding required runId.
func BenchCodeExecInputSchema() map[string]any {
	return deriveBenchInputSchema(CodeExecInputSchema())
}

func deriveBenchInputSchema(schema map[string]any) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	delete(props, "cwd")
	props["runId"] = map[string]any{
		"type":        "string",
		"description": "Active runId returned by bench_start.",
	}
	schema["required"] = []string{"runId"}
	return schema
}
