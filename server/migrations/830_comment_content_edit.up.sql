-- A pin, resolution or reaction also changes updated_at. Only a body edit
-- can turn an old comment into a new request during an active run.
ALTER TABLE comment ADD COLUMN content_edited_at timestamptz;
