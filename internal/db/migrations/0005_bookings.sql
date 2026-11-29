-- Bookings on programme events (dive trips): who is on a trip, the wait
-- list and whether the deposit has been paid.

INSERT IGNORE INTO roles (name, description) VALUES
  ('treasurer', 'Treasurer: sees every trip''s bookings and marks deposits as paid');

-- One member on one event. status:
--   approved  on the trip (takes a space, paid or not)
--   waitlist  waiting, in waitlist_position order
--   cancelled no longer on the trip (kept for the record, can be re-added)
--   requested reserved for members asking for a place themselves (not used yet)
-- Members are archived, not deleted; a member with bookings cannot be deleted
-- (RESTRICT), so a deposit record never disappears with them.
CREATE TABLE programme_bookings (
  id                 INT UNSIGNED NOT NULL AUTO_INCREMENT,
  event_id           INT UNSIGNED NOT NULL,
  member_id          INT UNSIGNED NOT NULL,
  status             VARCHAR(10)  NOT NULL CHECK (status IN ('requested', 'waitlist', 'approved', 'cancelled')),
  waitlist_position  INT          NULL COMMENT 'order on the wait list, 1 first; NULL in other statuses',
  waitlisted_at      DATETIME     NULL COMMENT 'when the booking was last put on the wait list; NULL in other statuses',
  note               VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'the dive manager''s note, e.g. boat handler',
  approved_at        DATETIME     NULL,
  approved_by        VARCHAR(254) NOT NULL DEFAULT '',
  deposit_paid_on    DATE         NULL COMMENT 'the date of the payment, NULL while unpaid',
  deposit_marked_at  DATETIME     NULL,
  deposit_marked_by  VARCHAR(254) NOT NULL DEFAULT '',
  approved_email_at  DATETIME     NULL COMMENT 'when the "you are approved" email was last sent',
  paid_email_at      DATETIME     NULL COMMENT 'when the "deposit received" email was last sent',
  waitlist_email_at  DATETIME     NULL COMMENT 'when the "you are on the wait list" email was last sent',
  created_at         DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at         DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uq_programme_bookings_event_member (event_id, member_id),
  KEY ix_programme_bookings_member (member_id),
  KEY ix_programme_bookings_status (event_id, status),
  CONSTRAINT fk_programme_bookings_event FOREIGN KEY (event_id) REFERENCES programme_events (id) ON DELETE CASCADE,
  CONSTRAINT fk_programme_bookings_member FOREIGN KEY (member_id) REFERENCES members (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- Small pieces of text the committee edits in the portal, e.g. the bank
-- details quoted in the "pay your deposit" email.
CREATE TABLE settings (
  name        VARCHAR(60)  NOT NULL,
  value       TEXT         NOT NULL,
  updated_at  DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  updated_by  VARCHAR(254) NOT NULL DEFAULT '',
  PRIMARY KEY (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
