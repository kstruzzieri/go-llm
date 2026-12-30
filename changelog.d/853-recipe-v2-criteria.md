### Added — Recipe format version 2 acceptance criteria and `/review` evaluation (#853)

- Recipe format version 2 adds optional ordered acceptance criteria with unique, single-line IDs and template text. `recipe.ExpandAll` expands the goal, context and criteria within one byte budget. Version 1 and the `recipe.Expand` signature remain supported.
- Workbench validates criterion templates and omits criterion text from its catalog and Markdown reports.
- `analysis.WithReviewCriteria` adds acceptance checks to structured reviews while keeping `ReviewRequest` comparable. `ReviewReport.Criteria` and `FormatReviewReport` show the status and evidence for each ID. Unmet criteria block approval and uncertain results require human review.
- Golem's `/review` and `/review --with <consultant>` evaluate the last checkpointed edit's screened criteria. Review stops before contacting either reviewer if IDs contain secrets or the complete set cannot be included safely.
