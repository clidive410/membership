# Plan: 2027 dive programme and trip bookings in the membership portal

Status: steps 1 to 3 live, step 4 (bookings) implemented 2026-11-29 without the Treasurer's
pending-deposits page; step 5 to do. Step 1 of "Delivery" implemented 2026-11-29 (branch `feat/programmes`; see "As implemented"
at the end and the README section "Programmes"). Steps 2 to 6 to do. Proposal of 2026-11-28. Target: everything live for the Christmas party (week of 30 Nov 2026),
where the 2027 programme is released.

## Goal
The Diving Officer enters the 2027 dive programme in the portal (`members.clidive.org`) and assigns a
dive manager to each trip. The WordPress Dive Programme page reads it from the portal and shows it only
from the release time set for the party, with the same public/members split as 2026. Dive managers run
their trip in the portal: add members, keep a wait list, change the number of spaces, record deposits
(also the Treasurer), and before the trip check memberships and medicals and print the emergency
contact list.

## How a trip works today (from the club documents)
Source: *Clidive Booking Policy* (Feb 2025), the 2026 Dive Programme page and its theme template.
- A member picks a trip on the Dive Programme and **emails the dive manager**. This stays for 2027.
- The dive manager accepts them or puts them on the **wait list** (spaces may be kept for boat handlers
  or experienced divers, so acceptance is the dive manager's decision, not first come first served).
- Once accepted, the member pays the **deposit** to the club with the trip's **deposit code** as the
  reference. Deposit plus the dive manager's confirmation secures the place.
- To book, the member must be paid up with **Clidive and BSAC** (no BSAC, no insurance).
- Before diving, the dive manager verifies current membership, BSAC membership and medical
  (*Dive Management Briefing Checklist*) and carries emergency contacts.
- 2026 programme fields per trip: from, to, location, dive type, grade (All, OD, AOD, SD, SD+, DEEP),
  spaces, cost, deposit, deposit code, dive manager, details. Public visitors see dates, location, dive
  type, grade, dive manager name and details. Signed-in active members also see spaces, cost (deposit),
  deposit code, the booking notes and the table of dive manager emails.

## Decisions (answers of 2026-11-28)
| Topic | Decision |
|---|---|
| Release | `publish at` date/time on the programme in the portal, plus a "Publish now" button. Nothing leaves the portal before it. |
| Deadline | Everything live by the party. |
| Dive manager | Exactly one member per trip, with a portal login. No free-text contacts ("Training" trips get a real person). |
| Who can be added | Members only. Expired members can be added but are flagged. |
| Spaces left | Total spaces minus everyone approved, whether or not the deposit is paid. |
| Medical | The member confirms a yearly self-declaration in the portal. The membership manager can override. |
| Approval email | Trip, dates, deposit amount, deposit code and club bank details, Reply-To the dive manager. |
| Later, not now | Members requesting a place themselves in the portal instead of emailing. |
| Generic (2026-11-28) | One model for every programme: any year, and the training programme, without new code or migrations. |
| No CSV | The emergency contact list is a print page only; nothing is exported as CSV. |

## Design

### 1. Roles and permissions
- New role `diving_officer`: create/edit/publish programmes and trips, assign dive managers, and
  everything a dive manager can do, on every trip.
- New role `treasurer`: see all trips and bookings, mark deposits paid or unpaid. No member records.
- **Dive manager is not a role**: it is `events.organiser_member_id`. Rights follow the assignment and
  end when the Diving Officer reassigns the trip.
- **The Diving Officer and admins can do everything a dive manager can, on every trip** (bookings,
  wait list, spaces, deposits, emails, checks, emergency contact list), so they can step in when a
  dive manager is away. Every trip page uses the one check `auth.Principal.CanRunEvent` (implemented
  with step 1): the trip's dive manager, or anyone who manages that kind of programme.
- `admin` gets all of the above. `membership_manager` additionally gets the medical override (section 5).
- Both new roles map to `clidive_member` in WordPress (no change to `clidive-sso.php` role mapping
  beyond ignoring unknown roles, which it must already tolerate: verify).

### 2. Data model (migration `0004_programmes.sql`)
The model is generic: a **programme** is a dated list of **events** of one **kind**, released at its
own time. The 2027 dive programme is one row; 2028, or the training programme, is another row created
in the UI. Nothing in the schema, routes or WordPress template names a year or "dive".
- `programme_kinds` (seeded, a lookup table so a new kind is an INSERT, not a code change):
  `slug` (`dive`, `training`), `name` ("Dive programme", "Training programme"), `event_label`
  ("Trip", "Course"), `organiser_label` ("Dive manager", "Contact"), and feature flags
  `uses_grade`, `uses_bookings`, `uses_deposit`, `uses_checks` that decide which columns, forms and
  pages appear. `dive` has all four on. `training` starts with all off (a plain published list, as the
  2026 training page) and can turn bookings on later without a migration.
- `programmes`: `kind_slug`, `year`, unique together; `title` (default "<kind name> <year>"), `intro`
  (text shown above the table), `members_notes` (members-only text, replaces the WordPress page body),
  `publish_at` DATETIME NULL, `published_at` DATETIME NULL. A programme is public when `published_at`
  is set, or `publish_at <= now()`. Each programme has its own release, so training can be released
  separately from diving.
- `events` (a dive trip or a course): `programme_id`, `starts_on`, `ends_on` NULL (training has
  open-ended and single-evening entries), `title` (dive type or course name), `location`, `grade` NULL
  (CHECK in All/OD/AOD/SD/SD+/DEEP), `spaces` NULL, `cost` and `deposit` (DECIMAL NULL, reuse
  `members.Money`), `cost_note` (free text beside or instead of the amount: training uses values such
  as "Free" or "c. £230"), `deposit_code` NULL (unique, e.g. `27SPAIN`, suggested from year +
  location), `details`, `status_note` (short highlighted line such as "Trip full, wait list in place";
  2026 used inline `<b>` for this), `organiser_member_id` (the dive manager), `cancelled_at`.
  Fields a kind does not use stay NULL and are hidden.
- `event_bookings`: `event_id`, `member_id` (unique together), `status` in
  `requested | waitlist | approved | cancelled`, `waitlist_position`, `deposit_paid_on` DATE NULL,
  `deposit_marked_by`, `medical_seen_by`/`medical_seen_on` (unused unless needed later), `note`,
  `approved_at`, `approved_by`, timestamps. `requested` is reserved for the future self-service flow
  and not used in 2027.
- `members`: add `medical_declared_on` DATE NULL, `medical_override_until` DATE NULL,
  `medical_override_by`, `medical_override_note`.
- `settings` (key/value): `deposit_bank_details` text used in the approval email, edited by admin or
  treasurer.
- Every change goes through the existing audit log (actor, before/after), including views of the
  emergency contact list.

### 3. Diving Officer: programmes and trips
- `/admin/programmes`: list of programmes with "New programme" (pick kind and year).
  `/admin/programmes/{kind}/{year}` (e.g. `dive/2027`): intro, members notes, release time,
  "Publish now" / "Unpublish", and the event table with add/edit/cancel.
- **Adding a year** is "New programme", optionally "copy events from <previous year>" which duplicates
  the events with dates moved to the same weekday a year later, unpublished, without bookings and with
  new deposit codes, for the Diving Officer to adjust.
- Who may manage a kind is a permission per kind (`programme.manage.dive` for `diving_officer`); a
  future `training_officer` role gets `programme.manage.training` with one line in the role map.
- Trip form: the 2026 fields plus a member search to pick the dive manager (server-side search form, no
  JavaScript, as the rest of the portal). Picking a member without a portal login offers to send the
  existing invitation email.
- "Preview" renders the programme exactly as members will see it, before release.

### 4. Dive manager: running a trip
- `/trips`: "My trips" for dive managers; all trips for Diving Officer, treasurer and admin.
- `/trips/{id}`: header with spaces (`approved / spaces`, wait list length), then three lists:
  approved, wait list (ordered, move up/down), cancelled.
- Actions:
  - **Add member** (search by name/email) to approved or to the wait list. Adding to approved when the
    trip is full is refused with "raise the spaces or use the wait list".
  - **Approve** from the wait list; **move back** to the wait list; **cancel** a booking.
  - **Mark deposit paid / not paid** with the date (dive manager, treasurer, Diving Officer).
  - **Change spaces** (dive manager and Diving Officer); cannot go below the approved count.
- Spaces left = `spaces` minus approved bookings. Unpaid approved bookings are highlighted with days
  since approval so the dive manager can chase or move them back.
- `/me` gains "My trips": the member's bookings with status and deposit state.

### 4a. Treasurer: pending deposits
- `/deposits` (treasurer, Diving Officer, admin; linked in the navigation for those roles): every
  approved booking whose deposit is not yet marked paid, across all programmes with deposits, in one
  table: deposit code, member, trip and dates, amount, dive manager, days since approval. Sorted by
  deposit code so it can be worked through beside the bank statement; filter by trip or code, and a
  total of the amount outstanding.
- Each row has "Mark paid" with the payment date (default today); several rows can be ticked and
  marked in one submit, as the existing bulk payments page. Marking paid here is the same action as
  on the trip page: it sends the "deposit received" email and is audit logged.
- A second tab "Recently paid" lists deposits marked in the last 60 days with who marked them and
  an "Undo" for mistakes (no email on undo).
- The treasurer sees name, email address, trip and deposit state: no member records or medical data.
  (Changed 2026-11-29: the email address is needed to write to someone who paid the wrong amount.)

### 5. Medical self-declaration
- `/me` shows the statement "I have completed the BSAC medical self-declaration and have no YES
  answers, or I hold a valid medical referee certificate" with a "Confirm" button (POST, CSRF). Only the
  date is stored, no health data. Valid 12 months; the member can re-confirm at any time.
- Membership manager override on the member page: "medical accepted until <date>" with a note (for
  members who handed in paper), audited.
- A member's medical is valid for a trip when the declaration date + 12 months, or the override date,
  is on or after the trip's last day.

### 6. Pre-trip checks and emergency contact list
- `/trips/{id}/checks`: one row per approved member with red/green for
  club membership (expiry on or after trip end, not archived), BSAC (number present and renewal date on
  or after trip end), medical (section 5), emergency contact present, deposit paid. Dive grade shown
  for reference against the trip grade. A summary line says "ready" or lists what is missing.
- `/trips/{id}/emergency-contacts`: print layout (browser print or save as PDF) with trip, dates,
  dive manager, and per diver: name, phone, BSAC number, emergency contact name, relation, phones and
  address. Print page only, no CSV or other file export. Wait-listed members are excluded.
- Access: that trip's dive manager, Diving Officer, admin. Each view is audit logged. The
  dive manager sees these details only for members on their own trip, never the member database.

### 7. Emails
Two new templates in `internal/web/templates/email/`, sent through the existing mailer, From
`MAIL_FROM`, Reply-To the dive manager (add Reply-To support to `internal/mail` if missing):
- **Approved**: trip, dates, dive manager, deposit amount, deposit code as payment reference, bank
  details from settings, "your place is confirmed when the deposit is received", link to the Booking
  Policy.
- **Deposit received**: place confirmed, trip, dates, dive manager, cost and balance.
Sent to the member's primary email when the status changes to approved, and when the deposit is first
marked paid. A send failure is shown to the dive manager and logged; it never blocks the change, and a
"Resend" button is on the booking row. No email for wait list moves or cancellation in this phase.
Volume is far inside the current Brevo limits.

### 8. WordPress integration and the timed release
- Portal endpoint `GET /api/programmes/{kind}/{year}` (JSON), which also returns the kind's labels
  and feature flags so the client knows which columns exist. Two views:
  - public: per trip dates, location, dive type, grade, dive manager **name**, details, status note,
    and `full: true|false`; plus the intro.
  - members: additionally spaces, spaces left, wait list length, cost, deposit, deposit code, dive
    manager **email**, and the booking notes.
  The members view requires `Authorization: Bearer <PROGRAMME_API_TOKEN>` (new Swarm secret shared by
  the portal and WordPress services, infra PR). WordPress calls it server-side; the token never reaches
  a browser.
- **Before release both views return 404**, whoever asks, so nothing can leak through WordPress, its
  cache or a curious member. Release is the portal's `publish_at` or the "Publish now" button.
- One new theme template `programme-portal-page.php` (blog repo) for every kind and year, set by page
  meta `programme_kind` and `programme_year`. A new year or the training programme is a new WordPress
  page with those two values, no theme change. Columns come from the kind's flags. It
  fetches the members view when `clidive_can_view_members_content()` is true, else the public view,
  and renders the same wide/narrow tables and notes as the 2026 template, so emails, cost, spaces and
  deposit codes appear only for signed-in active members (and the existing "members should login" /
  expired notes stay). Dive manager emails are rendered from the trips instead of the hand-kept ACF
  contacts table.
- **The URL stays `https://www.clidive.org/diving/dive-programme/`.** The existing page switches to
  the new template and has only `programme_kind`; the year is chosen per request:
  - no parameter: the latest *released* year from the portal
    (`GET /api/programmes/{kind}/current`). While the portal has released nothing, the page renders
    the 2026 ACF data exactly as today, so switching the template before the party changes nothing
    visible. At release the same URL flips to 2027 within a minute.
  - `?programme=2027`: that year. A released year is shown to anyone (this is also how 2026 stays
    reachable afterwards, with an "Earlier years" link; 2026 comes from ACF, later years from the
    portal). An **unreleased** year is shown only to signed-in users whose portal roles include
    `diving_officer` or `admin`, or WordPress editors: WordPress then adds `preview=1` to its
    server-side call, which the portal accepts only with the API token. Everyone else gets the
    default page, with no hint that the year exists. Preview responses are never cached.
  - The parameter is `programme`, not `year`: `year` is a reserved WordPress query variable (date
    archives) and breaks page URLs.
- New column "Spaces left" for members (e.g. `3 of 10`, or "Full, wait list").
- Caching: WordPress transient for 60 seconds per view; a 404 is never cached, so the page flips
  within a minute of release without anyone touching WordPress.
- No new WordPress page or menu change is needed for a new year. WordPress's own scheduled
  publishing is not used, and the Diving Officer (not a website editor) owns the release.
- The 2026 dive page and the current training page keep their ACF data and templates unchanged. The
  training page moves to the portal whenever the training team is ready: create the `training`
  programme, enter the courses, switch the page template.

### 9. Later (not in this plan)
- Members request a place from the programme page (`requested` status, already in the schema), replacing
  the email to the dive manager. This changes the club process and is postponed.
- Balance payments and trip accounts, bank statement matching by deposit code, cancellation emails,
  guests, calendar feed.

## Delivery
| Step | Repo | Content |
|---|---|---|
| 1 | membership | Migration with kinds, roles, programme and event admin, copy from previous year, preview, JSON API with release gate. |
| 2 | infra | `PROGRAMME_API_TOKEN` secret for both services. |
| 3 | blog | Portal-backed page template on the existing Dive Programme page, 2026 ACF fallback, `?programme=` preview. |
| 4 | membership | Bookings, wait list, spaces, deposits, treasurer's pending deposits page, the two emails, "My trips" on `/me`. |
| 5 | membership | Medical self-declaration and override, checks page, emergency contact list. |
| 6 | people | Grant `diving_officer` and `treasurer`; Diving Officer loads the trips and sets the release time; dive managers get logins. |

Steps 1 to 3 are what the party strictly needs; they ship first so the Diving Officer can start
entering trips while 4 and 5 are finished. Each step is its own PR with handler tests and MariaDB
integration tests, as the existing features.

## Risks
- **One week for everything.** If time runs out, steps 4 and 5 can go live days after the party
  without affecting the release: no 2027 trip runs before January.
- **Release at the party fails live.** Mitigation: rehearse with a throw-away programme year on
  production the day before; the "Publish now" button is the fallback for a wrong time.
- **Dive managers without a working login** on the night. Invite them when they are assigned (step 6),
  not at the party.
- **Stale member data** (BSAC renewal dates, emergency contacts) makes the checks page red. Expected in
  the first trips; the page is advisory and the dive manager decides.
- **Emergency contacts are sensitive.** Per-trip access only, audit logged, no storage outside the
  portal apart from what the dive manager prints.

## Needed from the club
1. Exact date and time of the release.
2. Bank details text for the approval email.
3. Who gets `diving_officer` and `treasurer` (member records).
4. The 2027 trip list, entered by the Diving Officer in the portal, with a real person as dive manager
   on each trip.
5. For training, later: the 2026 training page lists "Training" as contact, not a person. Decide then
   whether a course contact must be a member (as for dive trips) or may be a shared address.

## As implemented

### Step 1 (2026-11-29, membership)
- The events table is `programme_events` (not `events`). `programme_kinds` also has `sort_order`.
- Permissions: the route permission `programmes.view` opens `/admin/programmes`; each handler then
  checks `programmes.manage.<kind>` (or `programmes.manage`, all kinds, which admins have).
- The role is granted with a "Diving officer" checkbox next to the access level on the member page and
  on `/admin/users` (`auth.AccessRequest.Extra`), or `membership user grant -role diving_officer`.
- The dive manager is picked from a list of all current members. No invitation is offered: every
  member can already sign in with an emailed link, which is all a dive manager needs.
- Copy from the previous year is a checkbox on "New programme" and always copies year - 1. Dates move by
  whole weeks to the same weekday and stay inside the new year; the dive managers are copied too.
- Release times are entered in Europe/London and stored in UTC.
- API as in section 8, at `/api/programmes/{kind}/{year}` and `/api/programmes/{kind}/current`, with
  `released` and `released_at` in the answer. A wrong token is 401; a missing one is the public view.
- Until bookings exist (step 4), `spaces_left` equals `spaces` (`programmes.Event.Availability` is the
  one place to change).
- `settings`, `event_bookings` and the medical columns are left to the steps that use them.

### Steps 2 and 3 (2026-11-29, infra and blog)
- As planned. The page template is the existing `dive-programme-page.php` with a partial
  (`programme-portal.php`); the plain page is cached for 60 seconds, "nothing released" included, and
  `?programme=YYYY` is not cached. Cancelled trips are not shown anywhere. The texts are Markdown.

### Step 4 (2026-11-29, membership): bookings
- Table `programme_bookings` (not `event_bookings`) and `settings`; role `treasurer`.
- Wording: "accepted" for an approved booking, "confirmed" only once the deposit is recorded, to match
  the Booking Policy ("only a deposit secures a place").
- A deposit record survives cancelling and the wait list, because the club keeps the money.
- **Every action that sends an email is confirmed on a page that shows the email first** (requested
  2026-11-29), including "Send again".
- A third email, "you are on the wait list" (requested 2026-11-29), when a member is put on the wait
  list or moved back to it. Section 7 had left wait list emails out.
- The trip page warns the dive manager when a member's Clidive membership or BSAC renewal ends before
  the trip's last day (the Booking Policy requires both); it does not block.
- Dive managers reach their trips from a card on `/me`; only the roles have "Trips" in the sidebar.
- Not done yet: `/deposits`, the Treasurer's list of pending deposits across trips with bulk marking
  (section 4a). The Treasurer can record deposits trip by trip in the meantime.

