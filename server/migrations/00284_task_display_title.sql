-- +goose Up
ALTER TABLE tasks ADD COLUMN display_title text NOT NULL DEFAULT ''
  CHECK (char_length(display_title) <= 80 AND display_title !~ '[[:cntrl:]]');

-- +goose Down
ALTER TABLE tasks DROP COLUMN display_title;
