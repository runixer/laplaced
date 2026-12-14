package storage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func strp(s string) *string { return &s }

func newProjectStore(t *testing.T) *Store {
	t.Helper()
	store, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)
	require.NoError(t, store.Init())
	return store
}

func TestProject_CreateGetList(t *testing.T) {
	store := newProjectStore(t)
	ctx := context.Background()
	user := ScopeID("u1")

	id, err := store.CreateProject(ctx, Project{UserID: user, Title: "Jumper", Summary: "back at armholes"},
		[]ProjectEntry{
			{Section: "gauge", Label: "own after wash", Value: "20 st x 30 rows / 10 cm", Source: SourceUser},
			{Section: "gauge", Label: "pattern author", Value: "18 x 29.5", Source: SourceExternal, SourceRef: "pattern"},
		},
		[]ProjectEvent{{Op: ProjectOpCreate, Reason: "start"}})
	require.NoError(t, err)

	p, err := store.GetProject(ctx, user, id)
	require.NoError(t, err)
	assert.Equal(t, "Jumper", p.Title)
	assert.Equal(t, ProjectActive, p.Status)
	assert.EqualValues(t, 1, p.Version)
	assert.NotNil(t, p.LastUsedAt)
	assert.Nil(t, p.ClosedAt)

	entries, err := store.GetProjectEntries(ctx, user, id)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "own after wash", entries[0].Label)
	assert.Equal(t, 1, entries[0].Position)
	assert.Equal(t, SourceExternal, entries[1].Source)
	assert.Equal(t, "pattern", entries[1].SourceRef)
	assert.Nil(t, entries[0].PrevValue)

	events, err := store.GetProjectEvents(ctx, user, id, 10)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, ProjectActorModel, events[0].Actor)

	list, err := store.ListProjects(ctx, user, ProjectActive)
	require.NoError(t, err)
	assert.Len(t, list, 1)
	list, err = store.ListProjects(ctx, user, ProjectCompleted)
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestProject_CreateValidation(t *testing.T) {
	store := newProjectStore(t)
	ctx := context.Background()
	_, err := store.CreateProject(ctx, Project{UserID: "u1", Title: "  "}, nil, nil)
	assert.Error(t, err)
	_, err = store.CreateProject(ctx, Project{Title: "x"}, nil, nil)
	assert.Error(t, err)
	_, err = store.CreateProject(ctx, Project{UserID: "u1", Title: "x", Status: "bogus"}, nil, nil)
	assert.Error(t, err)
	_, err = store.CreateProject(ctx, Project{UserID: "u1", Title: "x"},
		[]ProjectEntry{{Section: "a", Label: "b", Value: "c", Source: "guess"}}, nil)
	assert.Error(t, err, "invalid source is rejected")
	list, err := store.ListProjects(ctx, "u1")
	require.NoError(t, err)
	assert.Empty(t, list, "failed create leaves nothing behind")
}

func TestProject_ApplyChange(t *testing.T) {
	store := newProjectStore(t)
	ctx := context.Background()
	user := ScopeID("u1")
	id, err := store.CreateProject(ctx, Project{UserID: user, Title: "Jumper"},
		[]ProjectEntry{{Section: "decisions", Label: "width", Value: "57 cm", Source: SourceAgreed}}, nil)
	require.NoError(t, err)

	v, err := store.ApplyProjectChange(ctx, ProjectChange{
		ProjectID: id, UserID: user, ExpectedVersion: 1,
		NextStep: strp("armholes"),
		Upserts: []ProjectEntry{
			{Section: "decisions", Label: "width", Value: "58 cm", Source: SourceAgreed, Note: "ease +12"},
			{Section: "progress", Label: "back", Value: "110 rows", Source: SourceUser},
		},
		Events: []ProjectEvent{{Op: ProjectOpSet, Section: "decisions", Label: "width", OldValue: strp("57 cm"), NewValue: strp("58 cm")}},
	})
	require.NoError(t, err)
	assert.EqualValues(t, 2, v)

	entries, err := store.GetProjectEntries(ctx, user, id)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, "58 cm", entries[0].Value)
	require.NotNil(t, entries[0].PrevValue)
	assert.Equal(t, "57 cm", *entries[0].PrevValue)
	assert.Equal(t, 1, entries[0].Position, "update keeps position")
	assert.Equal(t, 2, entries[1].Position, "new entry appended")

	// Same value again keeps prev_value.
	_, err = store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: user, ExpectedVersion: 2,
		Upserts: []ProjectEntry{{Section: "decisions", Label: "width", Value: "58 cm", Source: SourceAgreed}}})
	require.NoError(t, err)
	entries, _ = store.GetProjectEntries(ctx, user, id)
	assert.Equal(t, "57 cm", *entries[0].PrevValue)

	// Stale version is rejected and changes nothing.
	_, err = store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: user, ExpectedVersion: 1,
		Upserts: []ProjectEntry{{Section: "decisions", Label: "width", Value: "64 cm", Source: SourceAgreed}}})
	assert.ErrorIs(t, err, ErrProjectVersionConflict)
	entries, _ = store.GetProjectEntries(ctx, user, id)
	assert.Equal(t, "58 cm", entries[0].Value)

	// Delete + status change + closed_at.
	done := ProjectCompleted
	_, err = store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: user, ExpectedVersion: 3,
		Status: &done, Deletes: []ProjectEntryKey{{Section: "progress", Label: "back"}}})
	require.NoError(t, err)
	p, err := store.GetProject(ctx, user, id)
	require.NoError(t, err)
	assert.Equal(t, ProjectCompleted, p.Status)
	assert.NotNil(t, p.ClosedAt)
	assert.Equal(t, "armholes", p.NextStep)
	entries, _ = store.GetProjectEntries(ctx, user, id)
	assert.Len(t, entries, 1)

	// Reopen clears closed_at.
	active := ProjectActive
	_, err = store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: user, ExpectedVersion: 4, Status: &active})
	require.NoError(t, err)
	p, _ = store.GetProject(ctx, user, id)
	assert.Nil(t, p.ClosedAt)

	_, err = store.ApplyProjectChange(ctx, ProjectChange{ProjectID: 999, UserID: user, ExpectedVersion: 1})
	assert.ErrorIs(t, err, ErrProjectNotFound)
}

func TestProject_TouchAndDelete(t *testing.T) {
	store := newProjectStore(t)
	ctx := context.Background()
	user := ScopeID("u1")
	id, err := store.CreateProject(ctx, Project{UserID: user, Title: "A", CreatedAt: time.Now().Add(-48 * time.Hour)}, nil, nil)
	require.NoError(t, err)
	before, _ := store.GetProject(ctx, user, id)

	require.NoError(t, store.TouchProjects(ctx, user, []int64{id}, time.Now()))
	after, _ := store.GetProject(ctx, user, id)
	assert.True(t, after.LastUsedAt.After(*before.LastUsedAt))
	assert.Equal(t, before.Version, after.Version, "touch does not bump version")

	require.NoError(t, store.DeleteProject(ctx, user, id))
	_, err = store.GetProject(ctx, user, id)
	assert.ErrorIs(t, err, ErrProjectNotFound)
	assert.ErrorIs(t, store.DeleteProject(ctx, user, id), ErrProjectNotFound)
}

func TestProjectUserIsolation(t *testing.T) {
	store := newProjectStore(t)
	ctx := context.Background()
	user1, user2 := ScopeID("u1"), ScopeID("u2")
	id1, err := store.CreateProject(ctx, Project{UserID: user1, Title: "Mine"},
		[]ProjectEntry{{Section: "s", Label: "l", Value: "v1", Source: SourceUser}}, nil)
	require.NoError(t, err)
	_, err = store.CreateProject(ctx, Project{UserID: user2, Title: "Theirs"}, nil, nil)
	require.NoError(t, err)

	t.Run("Get - cannot read other users' project", func(t *testing.T) {
		_, err := store.GetProject(ctx, user2, id1)
		assert.ErrorIs(t, err, ErrProjectNotFound)
		entries, err := store.GetProjectEntries(ctx, user2, id1)
		require.NoError(t, err)
		assert.Empty(t, entries)
		events, err := store.GetProjectEvents(ctx, user2, id1, 10)
		require.NoError(t, err)
		assert.Empty(t, events)
	})
	t.Run("List - only own projects", func(t *testing.T) {
		list, err := store.ListProjects(ctx, user1)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, "Mine", list[0].Title)
	})
	t.Run("Apply - cannot modify other users' project", func(t *testing.T) {
		_, err := store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id1, UserID: user2, ExpectedVersion: 1,
			Title: strp("hijacked"), Upserts: []ProjectEntry{{Section: "s", Label: "l", Value: "evil", Source: SourceUser}}})
		assert.ErrorIs(t, err, ErrProjectNotFound)
		p, _ := store.GetProject(ctx, user1, id1)
		assert.Equal(t, "Mine", p.Title)
		entries, _ := store.GetProjectEntries(ctx, user1, id1)
		assert.Equal(t, "v1", entries[0].Value)
	})
	t.Run("Touch/Delete - cannot affect other users' project", func(t *testing.T) {
		before, _ := store.GetProject(ctx, user1, id1)
		require.NoError(t, store.TouchProjects(ctx, user2, []int64{id1}, time.Now().Add(time.Hour)))
		after, _ := store.GetProject(ctx, user1, id1)
		assert.Equal(t, before.LastUsedAt.Unix(), after.LastUsedAt.Unix())
		assert.ErrorIs(t, store.DeleteProject(ctx, user2, id1), ErrProjectNotFound)
		_, err := store.GetProject(ctx, user1, id1)
		assert.NoError(t, err)
	})
	t.Run("Reset - removes only own projects", func(t *testing.T) {
		require.NoError(t, store.ResetUserData(user2))
		list, _ := store.ListProjects(ctx, user2)
		assert.Empty(t, list)
		list, _ = store.ListProjects(ctx, user1)
		assert.Len(t, list, 1)
		entries, _ := store.GetProjectEntries(ctx, user1, id1)
		assert.Len(t, entries, 1)
	})
}
