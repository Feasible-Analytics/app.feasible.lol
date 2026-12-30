//
// users_test.go
// People, their teams, and deleting an account for real.
//
// Created: 2026-08-30
// Copyright (c) 2026 Cloudmanic Labs, LLC. All rights reserved.
//

package auth

import (
	"context"
	"testing"

	"github.com/Feasible-Analytics/app.feasible.lol/internal/lifecycle"
)

// TestCreateUserMakesATeam checks that signing up produces a person, an account
// and the membership joining them. A user without a team can do nothing at all,
// so the three rows have to arrive together or not at all.
func TestCreateUserMakesATeam(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()

	user, team, err := s.CreateUser(ctx, "Person@Example.com", "Person", "hash", "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	if user.Email != "person@example.com" {
		t.Errorf("email was not normalised: got %q", user.Email)
	}

	if team.TrialEndsAt <= s.Now().Unix() {
		t.Errorf("trial should end in the future, got %d", team.TrialEndsAt)
	}

	var role string
	if err := db.QueryRow("SELECT role FROM team_memberships WHERE team_id = ? AND user_id = ?",
		team.ID, user.ID).Scan(&role); err != nil {
		t.Fatalf("read membership: %v", err)
	}

	if role != "owner" {
		t.Errorf("the person who signed up should own the team, got %q", role)
	}
}

// TestCreateUserNeverReusesADeletedTeamID protects a permanent analytics
// tombstone from being mistaken for a later signup after the durable settings
// deletion path completes its audit.
func TestCreateUserNeverReusesADeletedTeamID(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()

	user, deleted, err := s.CreateUser(ctx, "deleted@example.com", "Deleted", "hash", "")
	if err != nil {
		t.Fatal(err)
	}
	purger := &lifecycle.Purger{Store: lifecycle.NewStore(db), DataDir: t.TempDir()}
	if err := purger.DeleteNow(ctx, user.ID, deleted.ID, s.Now()); err != nil {
		t.Fatal(err)
	}

	_, replacement, err := s.CreateUser(ctx, "replacement@example.com", "Replacement", "hash", "")
	if err != nil {
		t.Fatal(err)
	}
	if replacement.ID <= deleted.ID {
		t.Fatalf("replacement team id is %d, want greater than deleted id %d", replacement.ID, deleted.ID)
	}
}

// TestCreateUserRejectsADuplicateEmail checks the driver's uniqueness error is
// turned into the sentinel the registration form branches on, and that a
// difference in case still collides — the column is COLLATE NOCASE and an
// address that differs only in case is the same mailbox.
func TestCreateUserRejectsADuplicateEmail(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	if _, _, err := s.CreateUser(ctx, "a@example.com", "", "hash", ""); err != nil {
		t.Fatalf("create user: %v", err)
	}

	if _, _, err := s.CreateUser(ctx, "A@Example.com", "", "hash", ""); err != ErrEmailTaken {
		t.Errorf("want ErrEmailTaken, got %v", err)
	}
}

// TestDisplayNameFallsBackToTheAddress checks the header never reads "Welcome,"
// with nothing after it for the majority of people who never fill in a name.
func TestDisplayNameFallsBackToTheAddress(t *testing.T) {
	if got := (&User{Email: "sam@example.com"}).DisplayName(); got != "sam" {
		t.Errorf("want %q, got %q", "sam", got)
	}

	if got := (&User{Email: "sam@example.com", Name: "Sam"}).DisplayName(); got != "Sam" {
		t.Errorf("want %q, got %q", "Sam", got)
	}
}

// TestRequire2FAIsATeamSetting checks the policy round-trips, since it is what
// the sign-in gate reads on every request.
func TestRequire2FAIsATeamSetting(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	user, team, err := s.CreateUser(ctx, "a@example.com", "", "hash", "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	if err := s.SetRequire2FA(ctx, team.ID, true); err != nil {
		t.Fatalf("set policy: %v", err)
	}

	reloaded, err := s.TeamForUser(ctx, user.ID)
	if err != nil {
		t.Fatalf("read team: %v", err)
	}

	if !reloaded.Require2FA {
		t.Error("the team-wide two-factor policy did not stick")
	}
}

// TestDeleteTeamRemovesEverything checks that deleting an account really
// deletes. A privacy product whose deletion leaves hidden rows has no honest
// answer to "what do you still hold about me".
func TestDeleteTeamRemovesEverything(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()

	user, team, err := s.CreateUser(ctx, "a@example.com", "", "hash", "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	if _, err := s.CreateSite(ctx, team.ID, "a.example.com", "", "Etc/UTC"); err != nil {
		t.Fatalf("create site: %v", err)
	}

	if _, _, err := s.CreateSession(ctx, user.ID, "Chrome on macOS"); err != nil {
		t.Fatalf("create session: %v", err)
	}

	purger := &lifecycle.Purger{Store: lifecycle.NewStore(db), DataDir: t.TempDir()}
	if err := purger.DeleteNow(ctx, user.ID, team.ID, s.Now()); err != nil {
		t.Fatalf("delete team: %v", err)
	}

	for _, query := range []string{
		"SELECT COUNT(*) FROM users",
		"SELECT COUNT(*) FROM teams",
		"SELECT COUNT(*) FROM sites",
		"SELECT COUNT(*) FROM user_sessions",
		"SELECT COUNT(*) FROM team_memberships",
	} {
		var count int
		if err := db.QueryRow(query).Scan(&count); err != nil {
			t.Fatalf("%s: %v", query, err)
		}

		if count != 0 {
			t.Errorf("%s left %d rows behind", query, count)
		}
	}
}

// TestTimeFormatRoundTrips covers the column's whole life: the default a new
// account is created with, a saved choice, and a value that must never survive
// a write. The clock is stored per person and read on every screen, so a value
// the render path cannot recognise would show up as a wrong time rather than as
// an error somebody notices.
func TestTimeFormatRoundTrips(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	user, _, err := s.CreateUser(ctx, "clock@example.com", "Clock", "hash", "")
	if err != nil {
		t.Fatal(err)
	}

	// A new account defers to the device rather than picking a dial for
	// somebody who has not been asked yet.
	if user.TimeFormat != "system" {
		t.Fatalf("a new user's time format = %q, want %q", user.TimeFormat, "system")
	}

	stored, err := s.UserByEmail(ctx, "clock@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if stored.TimeFormat != "system" {
		t.Fatalf("the stored default read back as %q, want %q", stored.TimeFormat, "system")
	}

	for _, test := range []struct {
		name    string
		written string
		want    string
	}{
		{"an explicit twelve is kept", "12", "12"},
		{"an explicit twenty-four is kept", "24", "24"},
		{"back to the device", "system", "system"},

		// Anything that is not a dial is stored as "system". The handler
		// whitelists it too, but a second caller must not be able to write a
		// value the render path would then have to guess about.
		{"an unknown value never reaches the column", "h12", "system"},
		{"an empty value never reaches the column", "", "system"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := s.UpdateProfile(ctx, user.ID, "Clock", "system", test.written); err != nil {
				t.Fatal(err)
			}

			after, err := s.UserByEmail(ctx, "clock@example.com")
			if err != nil {
				t.Fatal(err)
			}

			if after.TimeFormat != test.want {
				t.Fatalf("wrote %q, read back %q, want %q", test.written, after.TimeFormat, test.want)
			}
		})
	}
}

// TestMembershipsForUserPutsTheirOwnTeamFirst checks the order the app relies
// on: the team a person owns leads, whatever order the rows were written in.
func TestMembershipsForUserPutsTheirOwnTeamFirst(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	_, joined, err := s.CreateUser(ctx, "boss@example.com", "Boss", "", "")
	if err != nil {
		t.Fatalf("create the first team: %v", err)
	}

	user, own, err := s.CreateUser(ctx, "person@example.com", "Person", "", "")
	if err != nil {
		t.Fatalf("create the person: %v", err)
	}

	if _, err := s.DB().ExecContext(ctx, `
		INSERT INTO team_memberships (team_id, user_id, role, created_at) VALUES (?, ?, 'admin', ?)
	`, joined.ID, user.ID, s.Now().Unix()); err != nil {
		t.Fatalf("join the first team: %v", err)
	}

	memberships, err := s.MembershipsForUser(ctx, user.ID)
	if err != nil {
		t.Fatalf("list memberships: %v", err)
	}

	if len(memberships) != 2 {
		t.Fatalf("expected both teams, got %d", len(memberships))
	}

	if memberships[0].Team.ID != own.ID || memberships[0].Role != "owner" {
		t.Errorf("the person's own team should lead, got team %d as %q", memberships[0].Team.ID, memberships[0].Role)
	}

	if memberships[1].Team.ID != joined.ID || memberships[1].Role != "admin" {
		t.Errorf("the joined team should follow, got team %d as %q", memberships[1].Team.ID, memberships[1].Role)
	}

	if memberships[0].Team.TrialEndsAt == 0 {
		t.Error("a membership should carry its team's trial deadline")
	}

	none, err := s.MembershipsForUser(ctx, user.ID+1000)
	if err != nil || len(none) != 0 {
		t.Errorf("somebody in no team should get an empty list, got %d (%v)", len(none), err)
	}
}
