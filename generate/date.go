package generate

import (
	"time"
)

type RandomDate struct {
	value time.Time
}

// String writes the time out as a literal both engines read.
//
// The layout used to be "15:03:04", which in Go's reference time is the hour
// twice and then the minute: the seconds were dropped and the minute written
// in their place, so a day held 1,440 distinct values instead of 86,400, and a
// timestamp column came out with an n_distinct sixty times too low.
func (r *RandomDate) String() string {
	return r.value.Format("2006-01-02 15:04:05")
}

func (r *RandomDate) IsQuotable() bool {
	return true
}

func NewRandomDate(minGeneratedTime, maxGeneratedTime *time.Time) *RandomDate {
	t := time.Unix(NewRandomIntRange(minGeneratedTime.Unix(), maxGeneratedTime.Unix()).value, 0)
	return &RandomDate{t}
}
