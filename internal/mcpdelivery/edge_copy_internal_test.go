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

// TestSpecOfDeliveryOwnCopy (contract v51): the draft's delivery setting
// shares no memory with the service's, so editing a draft never changes the
// service it was made from.
func TestSpecOfDeliveryOwnCopy(t *testing.T) {
	sv := apiv1.Service{Delivery: &apiv1.ServiceDelivery{Mode: apiv1.DeliverySite, MaxBodyBytes: 1 << 20,
		DNS: &apiv1.ZoneDNS{ProviderID: "dnsp_x", TTL: 60}}}
	spec := specOf(sv)
	in := DraftSaveIn{Delivery: &DeliveryEdit{DNS: &SiteDNSIn{TTL: 300}}}
	if err := in.patchDelivery(&spec); err != nil {
		t.Fatal(err)
	}
	spec.Delivery.MaxBodyBytes = 2048
	if sv.Delivery.DNS.TTL != 60 || sv.Delivery.MaxBodyBytes != 1<<20 || spec.Delivery.DNS.TTL != 300 || spec.Delivery.DNS.ProviderID != "dnsp_x" {
		t.Errorf("service %+v %+v, draft %+v %+v", sv.Delivery, sv.Delivery.DNS, spec.Delivery, spec.Delivery.DNS)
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
