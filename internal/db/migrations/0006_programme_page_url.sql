-- Where the website shows a kind of programme. The administration page of a
-- programme links there, with ?programme=<year>, so that the Diving Officer
-- can look at a year on the website itself. Empty: no link.

ALTER TABLE programme_kinds
  ADD COLUMN page_url VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'the website page of this kind of programme' AFTER organiser_label;

UPDATE programme_kinds SET page_url = 'https://www.clidive.org/diving/dive-programme/' WHERE slug = 'dive';
UPDATE programme_kinds SET page_url = 'https://www.clidive.org/training/training-programme/' WHERE slug = 'training';
