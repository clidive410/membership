-- Programmes: a dated list of events of one kind (the dive programme, the
-- training programme), one per kind and year, each released at its own time.
-- Nothing here names a year or "dive": a new year is a programmes row, a new
-- kind is a programme_kinds row.

INSERT IGNORE INTO roles (name, description) VALUES
  ('diving_officer', 'Diving Officer: creates and releases the dive programme and assigns dive managers');

-- What a kind of programme is called and which features its events use.
-- The uses_ flags decide which columns, form fields and pages appear.
CREATE TABLE programme_kinds (
  slug             VARCHAR(20)  NOT NULL,
  name             VARCHAR(60)  NOT NULL COMMENT 'e.g. Dive programme',
  event_label      VARCHAR(30)  NOT NULL COMMENT 'what one entry is called, e.g. Trip',
  organiser_label  VARCHAR(30)  NOT NULL COMMENT 'e.g. Dive manager',
  uses_grade       BOOLEAN      NOT NULL DEFAULT FALSE,
  uses_bookings    BOOLEAN      NOT NULL DEFAULT FALSE COMMENT 'spaces, bookings and wait list',
  uses_deposit     BOOLEAN      NOT NULL DEFAULT FALSE COMMENT 'deposit amount and deposit code',
  uses_checks      BOOLEAN      NOT NULL DEFAULT FALSE COMMENT 'pre-trip checks and emergency contact list',
  sort_order       INT          NOT NULL DEFAULT 0,
  PRIMARY KEY (slug)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

INSERT INTO programme_kinds (slug, name, event_label, organiser_label, uses_grade, uses_bookings, uses_deposit, uses_checks, sort_order) VALUES
  ('dive', 'Dive programme', 'Trip', 'Dive manager', TRUE, TRUE, TRUE, TRUE, 10),
  ('training', 'Training programme', 'Course', 'Contact', FALSE, FALSE, FALSE, FALSE, 20);

-- A programme is released when published_at is set (the Publish now button)
-- or when publish_at has passed (the timed release). Both are UTC.
CREATE TABLE programmes (
  id             INT UNSIGNED      NOT NULL AUTO_INCREMENT,
  kind_slug      VARCHAR(20)       NOT NULL,
  year           SMALLINT UNSIGNED NOT NULL,
  title          VARCHAR(120)      NOT NULL,
  intro          TEXT              NOT NULL COMMENT 'plain text shown above the list, to everyone',
  members_notes  TEXT              NOT NULL COMMENT 'plain text shown to signed-in members only',
  publish_at     DATETIME          NULL,
  published_at   DATETIME          NULL,
  created_at     DATETIME          NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at     DATETIME          NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uq_programmes_kind_year (kind_slug, year),
  CONSTRAINT fk_programmes_kind FOREIGN KEY (kind_slug) REFERENCES programme_kinds (slug)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- One dive trip or course. Fields a kind does not use stay NULL or empty.
CREATE TABLE programme_events (
  id                   INT UNSIGNED      NOT NULL AUTO_INCREMENT,
  programme_id         INT UNSIGNED      NOT NULL,
  starts_on            DATE              NOT NULL,
  ends_on              DATE              NULL COMMENT 'NULL: a single day or open-ended',
  title                VARCHAR(255)      NOT NULL COMMENT 'dive type or course name',
  location             VARCHAR(255)      NOT NULL DEFAULT '',
  grade                VARCHAR(10)       NULL CHECK (grade IS NULL OR grade IN ('All', 'OD', 'AOD', 'SD', 'SD+', 'DEEP')),
  spaces               SMALLINT UNSIGNED NULL,
  cost                 DECIMAL(10,2)     NULL,
  deposit              DECIMAL(10,2)     NULL,
  cost_note            VARCHAR(255)      NOT NULL DEFAULT '' COMMENT 'free text beside or instead of the amount, e.g. Free',
  deposit_code         VARCHAR(20)       NULL COMMENT 'payment reference, e.g. 27SPAIN',
  details              TEXT              NOT NULL,
  status_note          VARCHAR(255)      NOT NULL DEFAULT '' COMMENT 'short highlighted line, e.g. Trip full',
  organiser_member_id  INT UNSIGNED      NULL COMMENT 'the dive manager',
  cancelled_at         DATETIME          NULL,
  created_at           DATETIME          NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at           DATETIME          NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uq_programme_events_code (deposit_code),
  KEY ix_programme_events_programme (programme_id, starts_on),
  KEY ix_programme_events_organiser (organiser_member_id),
  CONSTRAINT fk_programme_events_programme FOREIGN KEY (programme_id) REFERENCES programmes (id) ON DELETE CASCADE,
  CONSTRAINT fk_programme_events_organiser FOREIGN KEY (organiser_member_id) REFERENCES members (id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
