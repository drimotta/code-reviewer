package review

// ReviewVerdictSchema returns a JSON Schema object describing the required
// structured output for a code review verdict.
//
// A fresh map is constructed on every call so downstream callers (such as HTTP
// provider adapters that attach schema metadata) cannot mutate shared state.
func ReviewVerdictSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"verdict", "summary", "criteria", "findings", "feedback"},
		"properties": map[string]any{
			"verdict": map[string]any{
				"type": "string",
				"enum": []string{
					string(VerdictApprove),
					string(VerdictRequestChanges),
					string(VerdictBlocked),
				},
				"description": "Overall review decision: APPROVE, REQUEST_CHANGES, or BLOCKED.",
			},
			"summary": map[string]any{
				"type":        "string",
				"description": "Concise executive summary of the review outcome.",
			},
			"criteria": map[string]any{
				"type":        "array",
				"description": "Evaluation of each supplied acceptance criterion.",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"status"},
					"properties": map[string]any{
						"id": map[string]any{
							"type": "string",
						},
						"description": map[string]any{
							"type": "string",
						},
						"status": map[string]any{
							"type": "string",
							"enum": []string{
								string(CriterionPass),
								string(CriterionFail),
								string(CriterionUnverified),
							},
						},
						"evidence": map[string]any{
							"type": "string",
						},
					},
				},
			},
			"findings": map[string]any{
				"type":        "array",
				"description": "Concrete defects, risks, or actionable suggestions.",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"severity", "message"},
					"properties": map[string]any{
						"severity": map[string]any{
							"type": "string",
							"enum": []string{
								string(SeverityBlocker),
								string(SeverityCritical),
								string(SeverityHigh),
								string(SeverityMedium),
								string(SeverityLow),
								string(SeverityNit),
							},
						},
						"file": map[string]any{
							"type": "string",
						},
						"line": map[string]any{
							"type": "integer",
						},
						"title": map[string]any{
							"type": "string",
						},
						"message": map[string]any{
							"type": "string",
						},
						"suggestion": map[string]any{
							"type": "string",
						},
					},
				},
			},
			"feedback": map[string]any{
				"type":        "string",
				"description": "Actionable guidance for the author when changes are needed or blocked.",
			},
		},
	}
}
