package geoip

import (
	"context"
	"encoding/json"
	"net/netip"
	"strings"
	"sync"

	apiv1 "eridian/api/v1"
	"eridian/internal/store"
)

// countries is the controller's own opened copy of the current database. It
// is opened at the first use and again after a refresh.
type countries struct {
	mu  sync.Mutex
	db  *DB
	sum string
}

// openCountries runs f with the current database, or returns false when the
// controller holds none. The lock is held while f reads, so a refresh never
// unmaps the file under it.
func (c *Controller) openCountries(f func(db *DB, sum string)) bool {
	st, err := c.store()
	if err != nil {
		return false
	}
	var rec apiv1.GeoIPRecord
	if err := st.View(context.Background(), func(r *store.ReadTx) error {
		res, err := r.Get(apiv1.ResourceGeoIP, apiv1.GeoIPRecordID)
		if err != nil {
			return err
		}
		return json.Unmarshal(res.Data, &rec)
	}); err != nil {
		return false
	}
	path := c.File(rec.SHA256)
	c.countries.mu.Lock()
	defer c.countries.mu.Unlock()
	if path == "" {
		return false
	}
	if c.countries.db == nil || c.countries.sum != rec.SHA256 {
		db, err := Open(path)
		if err != nil {
			c.log.Warn("cannot open the IP geolocation database", "sha256", rec.SHA256, "err", err)
			return false
		}
		if c.countries.db != nil {
			_ = c.countries.db.Close()
		}
		c.countries.db, c.countries.sum = db, rec.SHA256
	}
	f(c.countries.db, c.countries.sum)
	return true
}

// Country implements publish.CountryDB on the controller, for the request
// check: the same answer the edges give from their copy.
func (c *Controller) Country(addr netip.Addr) (code string, loaded bool) {
	loaded = c.openCountries(func(db *DB, _ string) {
		loc, _ := db.Lookup(addr)
		code = strings.ToUpper(loc.Country)
	})
	return code, loaded
}

// SHA256 implements publish.CountryDB: the current database, "" without one.
func (c *Controller) SHA256() (sum string) {
	c.openCountries(func(_ *DB, s string) { sum = s })
	return sum
}
