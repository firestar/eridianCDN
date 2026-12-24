package mcpdelivery

import (
	"reflect"
	"testing"

	apiv1 "eridian/api/v1"
)

// TestSpecOfCopiesEveryField: a draft made from a service must keep every
// setting, or saving it would take protection away.
func TestSpecOfCopiesEveryField(t *testing.T) {
	var sv apiv1.Service
	fill(reflect.ValueOf(&sv).Elem())
	spec := reflect.ValueOf(specOf(sv))
	for i := range spec.NumField() {
		f := spec.Type().Field(i)
		if f.Name == "Schema" {
			continue
		}
		if got, want := spec.Field(i).Interface(), reflect.ValueOf(sv).FieldByName(f.Name).Interface(); spec.Field(i).IsZero() || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: draft has %+v, service %+v", f.Name, got, want)
		}
	}
}

// fill sets every field v has to something other than zero.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			fill(v.Field(i))
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint64:
		v.SetUint(1)
	default:
		panic("fill: " + v.Type().String())
	}
}
