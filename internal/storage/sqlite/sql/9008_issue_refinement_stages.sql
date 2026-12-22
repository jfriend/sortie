ALTER TABLE issue_refinements ADD COLUMN current_stage TEXT NOT NULL DEFAULT '';
ALTER TABLE issue_refinements ADD COLUMN completed_stages_json TEXT NOT NULL DEFAULT '[]';
