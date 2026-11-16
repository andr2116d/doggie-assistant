package prompts

import (
	"testing"
	"time"
)

func TestUsageNotices(t *testing.T) {
	utc5 := time.FixedZone("UTC-5", -5*3600)
	now := time.Date(2026, 10, 25, 18, 51, 0, 0, utc5) // a Sunday
	for _, tc := range []struct {
		name, lang string
		renews     time.Time
		low        bool
		want       string
	}{
		{"today", "es", time.Date(2026, 10, 25, 21, 10, 0, 0, utc5), false,
			"Ahora no puedo pensar: se me acabó la cuota y se renueva a las 21:10. Las tareas en curso siguen."},
		{"region", "es-419", time.Date(2026, 10, 25, 21, 10, 0, 0, utc5), true,
			"Ojo: me queda poca cuota para pensar. Se renueva a las 21:10."},
		{"another zone", "es", time.Date(2026, 10, 26, 2, 10, 0, 0, time.UTC), true,
			"Ojo: me queda poca cuota para pensar. Se renueva a las 21:10."},
		{"one o'clock", "es", time.Date(2026, 10, 26, 1, 5, 0, 0, utc5), true,
			"Ojo: me queda poca cuota para pensar. Se renueva mañana a la 1:05."},
		{"this week", "es", time.Date(2026, 10, 28, 9, 0, 0, 0, utc5), false,
			"Ahora no puedo pensar: se me acabó la cuota y se renueva el miércoles a las 9:00. Las tareas en curso siguen."},
		{"later", "es", time.Date(2026, 11, 3, 9, 0, 0, 0, utc5), true,
			"Ojo: me queda poca cuota para pensar. Se renueva el 3/11 a las 9:00."},
		{"unknown", "es", time.Time{}, false,
			"Ahora no puedo pensar: se me acabó la cuota por un rato. Las tareas en curso siguen."},
		{"past", "es", now.Add(-time.Minute), true, "Ojo: me queda poca cuota para pensar."},
		{"english tomorrow", "en", time.Date(2026, 10, 26, 0, 30, 0, 0, utc5), false,
			"I can't think right now: I've run out of quota, and it renews tomorrow at 0:30. Tasks already running carry on."},
		{"english this week", "en", time.Date(2026, 10, 31, 21, 10, 0, 0, utc5), true,
			"Heads up: I'm running low on quota. It renews on Saturday at 21:10."},
		{"english later", "en", time.Date(2026, 11, 2, 21, 10, 0, 0, utc5), true,
			"Heads up: I'm running low on quota. It renews on Nov 2 at 21:10."},
		{"other language", "qu", time.Time{}, true, "Heads up: I'm running low on quota."},
		{"blank language", " ", time.Date(2026, 10, 25, 21, 10, 0, 0, utc5), true,
			"Heads up: I'm running low on quota. It renews at 21:10."},
	} {
		got := UsageSpent(tc.lang, tc.renews, now)
		if tc.low {
			got = UsageLow(tc.lang, tc.renews, now)
		}
		if got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// Days are counted on the calendar, even across a change of daylight time.
func TestCalendarDays(t *testing.T) {
	madrid, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Skip(err)
	}
	now := time.Date(2026, 10, 24, 23, 30, 0, 0, madrid) // the night before the clocks go back
	for renews, want := range map[time.Time]int{
		time.Date(2026, 10, 24, 23, 59, 0, 0, madrid): 0,
		time.Date(2026, 10, 25, 0, 1, 0, 0, madrid):   1,
		time.Date(2026, 10, 25, 23, 59, 0, 0, madrid): 1,
		time.Date(2026, 10, 26, 0, 0, 0, 0, madrid):   2,
		time.Date(2026, 10, 31, 12, 0, 0, 0, madrid):  7,
	} {
		if got := calendarDays(now, renews); got != want {
			t.Errorf("calendarDays to %s = %d, want %d", renews, got, want)
		}
	}
}

func TestTimerOver(t *testing.T) {
	for _, tc := range []struct {
		lang, label string
		d           time.Duration
		want        string
	}{
		{"es", "té", 3 * time.Minute, "Se acabó el tiempo: té (3 min)."},
		{"es-419", "", 90 * time.Second, "Se acabó el tiempo: terminó tu temporizador de 1 min 30 s."},
		{"en", "tea", 45 * time.Second, "Time's up: tea (45 s)."},
		{"en", " ", 90 * time.Minute, "Time's up: your 1 h 30 min timer is over."},
		{"qu", "", 2*time.Hour + 30*time.Second, "Time's up: your 2 h timer is over."},
		{"en", "", 0, "Time's up: your 0 s timer is over."},
	} {
		if got := TimerOver(tc.lang, tc.label, tc.d); got != tc.want {
			t.Errorf("TimerOver(%q, %q, %v) = %q, want %q", tc.lang, tc.label, tc.d, got, tc.want)
		}
	}
}

func TestClockReached(t *testing.T) {
	for _, tc := range []struct {
		lang, label  string
		hour, minute int
		want         string
	}{
		{"es", "llamar al banco", 19, 30, "Son las 19:30: llamar al banco."},
		{"es-419", "", 7, 5, "Son las 7:05, la hora que me pediste."},
		{"es", "dormir", 1, 0, "Es la 1:00: dormir."},
		{"en", "call the bank", 19, 30, "It's 19:30: call the bank."},
		{"qu", " ", 0, 0, "It's 0:00, the time you asked me for."},
	} {
		if got := ClockReached(tc.lang, tc.label, tc.hour, tc.minute); got != tc.want {
			t.Errorf("ClockReached(%q, %q, %d, %d) = %q, want %q", tc.lang, tc.label, tc.hour, tc.minute, got, tc.want)
		}
	}
}

func TestLate(t *testing.T) {
	if got := Late("es-419", 12*time.Minute); got != " Te aviso con 12 min de retraso." {
		t.Errorf("Late(es) = %q", got)
	}
	if got := Late("qu", 90*time.Second); got != " I'm telling you 1 min 30 s late." {
		t.Errorf("Late(other) = %q", got)
	}
}
