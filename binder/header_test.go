package binder

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func Benchmark_HeaderBinder_Bind(b *testing.B) {
	b.ReportAllocs()

	binder := &HeaderBinding{EnableSplitting: true}

	var user benchUser

	req := acquireRequest(b)
	req.Header.Set("name", "john")
	req.Header.Set("age", "42")
	req.Header.Set("posts", "post1,post2,post3")

	var err error
	for b.Loop() {
		err = binder.Bind(req, &user)
	}

	requireJohn42(b, err, user.Name, user.Age, user.Posts)
}

func Test_HeaderBinder_Bind_Splitting_StringMapNotSplit(t *testing.T) {
	t.Parallel()
	b := &HeaderBinding{EnableSplitting: true}

	const userAgent = "Mozilla/5.0 (X11; Linux) AppleWebKit/537.36 (KHTML, like Gecko)"

	req := acquireRequest(t)
	req.Header.Set("User-Agent", userAgent)

	// A map[string]string keeps one value per key, so nothing is split.
	stringMap := make(map[string]string)
	require.NoError(t, b.Bind(req, &stringMap))
	require.Equal(t, userAgent, stringMap["User-Agent"])

	// A map[string][]string holds every piece.
	sliceMap := make(map[string][]string)
	require.NoError(t, b.Bind(req, &sliceMap))
	require.Equal(t, []string{"Mozilla/5.0 (X11; Linux) AppleWebKit/537.36 (KHTML", "like Gecko)"}, sliceMap["User-Agent"])
}

type Tenant struct {
	ID string `header:"X-Tenant-Id" respHeader:"X-Tenant-Id"`
}

type Scope struct{ Tenant }

// SelfScope embeds a pointer that leads back to it, which promotes nothing: its name is the only way to what is behind.
type SelfScope struct {
	*SelfScope
	Tenant
}

// RingScope and RingLink embed pointers to each other.
type RingScope struct {
	*RingLink
	Tenant
}

type RingLink struct{ *RingScope }

// Test_HeaderBinder_Bind_Promoted pins, for the response header as well, that a field promoted from an embedded struct binds from its own header, in any
// case, and not from one named after the struct as well, which is no name of it for c.Get.
func Test_HeaderBinder_Bind_Promoted(t *testing.T) {
	t.Parallel()
	type scoped struct {
		Scope
		Nested Scope
		Named  Tenant  `header:"Named" respHeader:"named"`
		Items  []Scope `header:"Items" respHeader:"items"`
	}
	type tagged struct {
		Tenant `header:"Owner" respHeader:"owner"`
	}
	type before struct {
		Tenant
		Other Tenant `header:"Tenant" respHeader:"tenant"`
	}
	type after struct {
		Other Tenant `header:"Tenant" respHeader:"tenant"`
		Tenant
	}
	type hidden struct {
		Tenant `header:"-" respHeader:"-"`
		Name   string `header:"X-Name" respHeader:"x-name"`
	}
	type pointer struct{ *Tenant }
	type named struct{ Tenant Tenant }
	type inCase struct {
		First  Scope `header:"Owner" respHeader:"Owner"`
		Second named `header:"owner" respHeader:"owner"` //nolint:tagliatelle // a name that differs in case only
	}
	type Owners struct {
		Second Scope `header:"owner" respHeader:"owner"` //nolint:tagliatelle // as above
	}
	type above struct {
		First named `header:"Owner" respHeader:"Owner"`
		Owners
	}
	type beside struct {
		Tenant
		Other named `header:"tenant" respHeader:"tenant"` //nolint:tagliatelle // as above
	}
	type Holder struct {
		Value Scope  `header:"Owner" respHeader:"owner"`
		Named Tenant `header:"Named" respHeader:"named"`
	}
	type ignored struct {
		Func func()         `header:"Owner" respHeader:"owner"`
		Map  map[int]string `header:"Named" respHeader:"named"`
		Holder
	}
	id := Tenant{ID: "a"}
	for _, tc := range []struct {
		want any
		name string // of the header, which holds "a"
	}{
		{name: "X-TENANT-id", want: &scoped{Scope: Scope{id}}},
		{name: "Tenant.X-Tenant-Id", want: &scoped{}},
		{name: "scope.x-tenant-id", want: &scoped{}},
		{name: "Scope.Tenant.X-Tenant-Id", want: &scoped{}},
		{name: "nested.X-Tenant-Id", want: &scoped{Nested: Scope{id}}},
		{name: "Nested.Tenant.X-Tenant-Id", want: &scoped{}},
		{name: "Named.X-Tenant-Id", want: &scoped{Named: id}},
		{name: "Items.0.X-Tenant-Id", want: &scoped{Items: []Scope{{id}}}},
		{name: "Items.0.Tenant.X-Tenant-Id", want: &scoped{}},
		{name: "X-Tenant-Id", want: &tagged{id}},
		{name: "Owner.X-Tenant-Id", want: &tagged{}},
		{name: "Tenant.X-Tenant-Id", want: &before{}},
		{name: "Tenant.X-Tenant-Id", want: &after{Other: id}},
		{name: "SelfScope.X-Tenant-Id", want: &SelfScope{SelfScope: &SelfScope{Tenant: id}}},
		{name: "SelfScope.Tenant.X-Tenant-Id", want: &SelfScope{}},
		{name: "owner.Tenant.X-Tenant-Id", want: &inCase{Second: named{id}}},
		{name: "Owner.Tenant.X-Tenant-Id", want: &inCase{}},
		{name: "OWNER.Tenant.X-Tenant-Id", want: &inCase{}},
		{name: "owner.Tenant.X-Tenant-Id", want: &above{First: named{id}}},
		{name: "tenant.X-Tenant-Id", want: &beside{}},
		{name: "Tenant.X-Tenant-Id", want: &hidden{}},
		{name: "X-Tenant-Id", want: &pointer{&id}},
		{name: "Tenant.X-Tenant-Id", want: &pointer{&Tenant{}}},
		{name: "RingLink.X-Tenant-Id", want: &RingScope{}},
		{name: "RingLink.RingScope.X-Tenant-Id", want: &RingScope{RingLink: &RingLink{&RingScope{Tenant: id}}}},
		{name: "Owner.Tenant.X-Tenant-Id", want: &ignored{}},
		{name: "Owner.X-Tenant-Id", want: &ignored{Holder: Holder{Value: Scope{id}}}},
		{name: "Named.X-Tenant-Id", want: &ignored{Holder: Holder{Named: id}}},
		{name: "Tenant.x", want: &map[string]string{"Tenant.x": "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var resp fasthttp.Response
			req := acquireRequest(t)
			req.Header.DisableNormalizing()
			resp.Header.DisableNormalizing()
			req.Header.Set(tc.name, "a")
			resp.Header.Set(tc.name, "a")
			out := reflect.New(reflect.TypeOf(tc.want).Elem()).Interface()
			require.NoError(t, (&HeaderBinding{}).Bind(req, out))
			require.Equal(t, tc.want, out)
			out = reflect.New(reflect.TypeOf(tc.want).Elem()).Interface()
			require.NoError(t, (&RespHeaderBinding{}).Bind(&resp, out))
			if reflect.TypeOf(tc.want).Elem().Kind() == reflect.Struct { // a map has the Content-Type as well
				require.Equal(t, tc.want, out)
			}
		})
	}
}
