package model

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestACLNormalise(t *testing.T) {
	a := ACL{Principals: []string{"grp:b", "org:all", "grp:b"}}
	require.True(t, a.Normalise())
	require.Equal(t, []string{"grp:b", "org:all"}, a.Principals)
	for _, bad := range []string{"grp:", "grp:A B", "legal", "usr:1", "org:other", "grp:x\ny"} {
		require.False(t, (&ACL{Principals: []string{bad}}).Normalise(), bad)
	}
	require.False(t, (&ACL{}).Normalise())
}

func TestACLAllows(t *testing.T) {
	u := User{ID: uuid.New(), Clearance: Internal, Groups: []string{"support"}}
	require.True(t, ACL{Principals: []string{"grp:support"}, Classification: Internal}.Allows(u))
	require.True(t, ACL{Principals: []string{"org:all"}}.Allows(u))
	require.True(t, ACL{Principals: []string{"usr:" + u.ID.String()}}.Allows(u))
	require.False(t, ACL{Principals: []string{"grp:support"}, Classification: Confidential}.Allows(u), "clearance too low")
	require.False(t, ACL{Principals: []string{"grp:legal"}}.Allows(u), "not a member")
}
