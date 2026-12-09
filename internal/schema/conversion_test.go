package schema

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestConversionRoundTrips(t *testing.T) {
	for format, original := range map[string]string{
		"json": `{"a":[1,2],"b":"<>&"}`,
		"xml":  `<a id="x"><entry>one</entry><entry>two</entry>&amp;</a>`,
		"csv":  "a,b\r\n1,\"b,c\"\r\n1,\"d\ne\"\r\n",
		"form": "a=one&a=two&b=%26",
	} {
		t.Run(format, func(t *testing.T) {
			value, err := DecodeFormat(format, []byte(original))
			if err != nil {
				t.Fatal(err)
			}
			wire, err := EncodeFormat(format, value)
			if err != nil {
				t.Fatal(err)
			}
			second, err := DecodeFormat(format, []byte(wire))
			if err != nil || !reflect.DeepEqual(value, second) {
				t.Fatalf("roundtrip: %v != %v (%v)", value, second, err)
			}
		})
	}
	for format, input := range map[string]string{
		"json": `{} []`, "xml": `<!DOCTYPE x [<!ENTITY a SYSTEM "file:///etc/hostname">]><x>&a;</x>`, "form": "a=%XX", "csv": "\"unterminated",
	} {
		if _, err := DecodeFormat(format, []byte(input)); err == nil {
			t.Errorf("malformed %s accepted", format)
		}
	}
	if _, err := EncodeFormat("form", map[string][]string{"a": {strings.Repeat("&", ConversionBytes/2)}}); err == nil {
		t.Fatal("expansion exceeded the encoded bound")
	}
}

func TestConversionCSVPreservesEmptyRecord(t *testing.T) {
	const wire = "first\n\"\"\nlast\n"
	value, err := DecodeFormat("csv", []byte(wire))
	if err != nil {
		t.Fatal(err)
	}
	got, err := EncodeFormat("csv", value)
	if err != nil || got != wire {
		t.Fatalf("encoded %q (%v)", got, err)
	}
}

func TestConversionXMLPreservesMixedContent(t *testing.T) {
	const original = `<doc xmlns="urn:doc">before<![CDATA[ & during]]><!--comment--> after<plain xmlns="">bare<child/></plain><section/>tail</doc>`
	value, err := DecodeFormat("xml", []byte(original))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"content":[{"text":"before \u0026 during after"},{"element":{"content":[{"text":"bare"},{"element":{"name":"child"}}],"name":"plain"}},{"element":{"name":"section","namespace":"urn:doc"}},{"text":"tail"}],"name":"doc","namespace":"urn:doc"}`
	got, err := EncodeFormat("json", value)
	if err != nil || got != want {
		t.Errorf("decoded %s (%v)", got, err)
	}
	wire, err := EncodeFormat("xml", value)
	if err != nil {
		t.Fatal(err)
	}
	again, err := DecodeFormat("xml", []byte(wire))
	if err != nil || !reflect.DeepEqual(value, again) {
		t.Fatalf("round trip changed mixed content or namespaces: %s (%v)", wire, err)
	}
}

func TestMappingPinnedFieldMap(t *testing.T) {
	compiled, err := CompileMapping(MappingDefinition{InputFormat: "json", OutputFormat: "json",
		Fields:      []MappingField{{Name: "bucket", Expression: "body.category"}, {Name: "number", Expression: "pinned.draw"}},
		GroupingKey: "body.category + ':' + pinned.id"})
	if err != nil {
		t.Fatal(err)
	}
	clock, draw := time.Now(), int64(7)
	for range 5 {
		got, err := compiled.Evaluate(context.Background(), []byte(`{"category":"invoice"}`), nil, PinnedInputs{Clock: &clock, Draw: &draw, ID: "day"})
		if err != nil || got.Output != `{"bucket":"invoice","number":7}` || got.GroupingKey != "invoice:day" {
			t.Fatalf("%#v %v", got, err)
		}
	}
}

func FuzzConversion(f *testing.F) {
	for _, seed := range []string{"{}", "<x/>", "\"\"\n", "a=1&a=2", "a,b\nc,d", `<!DOCTYPE svg SYSTEM "https://invalid.example/schema">`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, format := range []string{"json", "xml", "csv", "form"} {
			value, err := DecodeFormat(format, []byte(s))
			if err != nil {
				continue
			}
			wire, err := EncodeFormat(format, value)
			if err != nil {
				continue
			}
			roundTrip, err := DecodeFormat(format, []byte(wire))
			if err != nil || !reflect.DeepEqual(value, roundTrip) {
				t.Fatalf("%s changed a supported value: %v", format, err)
			}
		}
	})
}

func TestMappingStableOutputAndGrouping(t *testing.T) {
	ctx := t.Context()
	pinned := PinnedInputs{ID: "fixed"}
	data := []byte(`{"nested":{"c":1,"a":3,"b":2}}`)
	t.Run("stable comprehensions", func(t *testing.T) {
		m, err := CompileMapping(MappingDefinition{InputFormat: "json", OutputFormat: "json",
			Expression: `body.nested.map(k,k)`, GroupingKey: `{'c':3,'a':1,'b':2}.map(k,k)[0]+body.nested.map(k,k)[0]+pinned.id`})
		if err != nil {
			t.Fatal(err)
		}
		for range 100 {
			got, err := m.Evaluate(ctx, data, nil, pinned)
			if err != nil || got.Output != `["a","b","c"]` || got.GroupingKey != "aafixed" {
				t.Fatalf("unstable mapping: %+v (%v)", got, err)
			}
		}
	})
	t.Run("colliding JSON keys", func(t *testing.T) {
		m, err := CompileMapping(MappingDefinition{InputFormat: "json", OutputFormat: "json",
			Expression: `{'nested':{'1':'string',1:'integer'}}`})
		if err != nil {
			t.Fatal(err)
		}
		for range 25 {
			got, err := m.Evaluate(ctx, data, nil, pinned)
			if err == nil || !strings.Contains(err.Error(), "keys collide") || got.Output != "" {
				t.Fatalf("colliding map returned %+v (%v)", got, err)
			}
		}
	})
}
