package checks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sermo/internal/severity"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadHwmon(t *testing.T) {
	root := t.TempDir()
	d := filepath.Join(root, "hwmon0")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d, "name"), "coretemp\n")
	writeFile(t, filepath.Join(d, "temp1_input"), "45000\n") // 45 °C
	writeFile(t, filepath.Join(d, "temp1_label"), "Core 0\n")
	writeFile(t, filepath.Join(d, "fan1_input"), "1200\n") // RPM
	writeFile(t, filepath.Join(d, "in1_input"), "3300\n")  // 3.3 V

	readings, err := readHwmon(root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, r := range readings {
		got[r.Kind] = r.Value
	}
	if got["temp"] != 45 || got["fan"] != 1200 || got["in"] != 3.3 {
		t.Fatalf("readings = %v, want temp 45 fan 1200 in 3.3", got)
	}
}

// An input that measures nothing — a disabled or faulty channel, or a
// temperature register saturated because no probe is attached — must not
// become the hottest sensor.
func TestReadHwmonSkipsChannelsThatMeasureNothing(t *testing.T) {
	root := t.TempDir()
	d := filepath.Join(root, "hwmon0")
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d, "name"), "nct6796\n")
	writeFile(t, filepath.Join(d, "temp1_input"), "37000\n")  // SYSTIN
	writeFile(t, filepath.Join(d, "temp2_input"), "127500\n") // AUXTIN, no probe
	writeFile(t, filepath.Join(d, "temp3_input"), "-128000\n")
	writeFile(t, filepath.Join(d, "temp4_input"), "60000\n")
	writeFile(t, filepath.Join(d, "temp4_enable"), "0\n")
	writeFile(t, filepath.Join(d, "temp5_input"), "61000\n")
	writeFile(t, filepath.Join(d, "temp5_fault"), "1\n")
	writeFile(t, filepath.Join(d, "fan1_input"), "0\n") // a stopped fan still counts

	readings, err := readHwmon(root)
	if err != nil {
		t.Fatal(err)
	}
	var temps []float64
	fans := 0
	for _, r := range readings {
		switch r.Kind {
		case sensorTemp:
			temps = append(temps, r.Value)
		case sensorFan:
			fans++
		}
	}
	if len(temps) != 1 || temps[0] != 37 || fans != 1 {
		t.Fatalf("temps = %v fans = %d, want only the 37 °C input and the fan", temps, fans)
	}
}

func sensorsWith(readings []SensorReading, chip string, preds ...levelPred) sensorsCheck {
	return sensorsCheck{
		name: "s", timeout: time.Second,
		sampler: func() ([]SensorReading, error) { return readings, nil },
		chip:    chip, preds: preds,
	}
}

func TestSensorsAggregatesAndThresholds(t *testing.T) {
	readings := []SensorReading{
		{Chip: "coretemp", Kind: "temp", Label: "Core 0", Value: 70},
		{Chip: "coretemp", Kind: "temp", Label: "Core 1", Value: 85}, // hottest
		{Chip: "nct6775", Kind: "fan", Label: "fan1", Value: 1500},
		{Chip: "nct6775", Kind: "fan", Label: "fan2", Value: 300}, // slowest
		{Chip: "nct6775", Kind: "in", Label: "Vcore", Value: 1.1},
	}
	// temp aggregate is the max -> alert when > 80.
	c := sensorsWith(readings, "", levelPred{"temp", ">", 80})
	res := c.Run(context.Background())
	if !res.OK {
		t.Errorf("temp max 85 > 80 should meet the alert condition: %s", res.Message)
	}
	if res.Data["temp"] != 85.0 || res.Data["fan"] != 300.0 {
		t.Errorf("aggregates = %v, want temp 85 fan 300", res.Data)
	}

	// fan aggregate is the min -> alert when a fan drops below 500.
	c = sensorsWith(readings, "", levelPred{"fan", "<", 500})
	if res := c.Run(context.Background()); !res.OK {
		t.Errorf("slowest fan 300 < 500 should alert: %s", res.Message)
	}

	// chip filter: only coretemp -> no fans matched.
	c = sensorsWith(readings, "coretemp", levelPred{"temp", ">", 80})
	if res := c.Run(context.Background()); res.Data["fan"] != nil {
		t.Errorf("chip filter should exclude fans: %v", res.Data)
	}

	// no matching inputs -> failure.
	c = sensorsWith(readings, "doesnotexist", levelPred{"temp", ">", 80})
	if res := c.Run(context.Background()); res.OK {
		t.Error("no matching inputs must fail")
	}
}

// Each predicate is an independent alarm ("alert when the hottest core exceeds
// 85 °C", "optional: alert on a stalled fan"): a coretemp-only check with a fan
// predicate has no fan reading, and that absent reading must not silence the
// temperature alarm, nor a healthy fan hide an overheating core.
func TestSensorsPredicatesAreIndependentAlarms(t *testing.T) {
	temp := levelPred{sensorTemp, ">", 85}
	fan := levelPred{sensorFan, "<", 400}
	hot := []SensorReading{
		{Chip: "coretemp", Kind: sensorTemp, Label: "Core 0", Value: 99},
		{Chip: "nct6775", Kind: sensorFan, Label: "fan1", Value: 1500},
	}
	res := sensorsWith(hot, "coretemp", temp, fan).Run(context.Background())
	if !res.OK || res.Unavailable {
		t.Fatalf("coretemp at 99 °C with a fan predicate but no fan reading: %+v, want the temperature alarm", res)
	}
	if !strings.Contains(res.Message, "temp 99 > 85") {
		t.Errorf("message %q, want the predicate that fired named", res.Message)
	}
	if res := sensorsWith(hot, "", temp, fan).Run(context.Background()); !res.OK {
		t.Errorf("99 °C with a healthy fan: %+v, want the temperature alarm", res)
	}

	stalled := []SensorReading{
		{Chip: "coretemp", Kind: sensorTemp, Label: "Core 0", Value: 50},
		{Chip: "nct6775", Kind: sensorFan, Label: "fan1", Value: 100},
	}
	if res := sensorsWith(stalled, "", temp, fan).Run(context.Background()); !res.OK || !strings.Contains(res.Message, "fan 100 < 400") {
		t.Errorf("stalled fan at a cool temperature: %+v, want the fan alarm", res)
	}

	healthy := []SensorReading{
		{Chip: "coretemp", Kind: sensorTemp, Label: "Core 0", Value: 50},
		{Chip: "nct6775", Kind: sensorFan, Label: "fan1", Value: 1500},
	}
	if res := sensorsWith(healthy, "", temp, fan).Run(context.Background()); res.OK || res.Unavailable {
		t.Errorf("healthy sensors: %+v, want no alarm", res)
	}
}

// A board whose temperature input is faulty still reports its voltages. They say
// nothing about the temperature, so the check has no verdict, but they stay
// readable.
func TestSensorsWithoutAPredicateReadingIsUnavailable(t *testing.T) {
	readings := []SensorReading{{Chip: "nct6775", Kind: sensorKindIn, Label: "Vcore", Value: 1.1}}
	res := sensorsWith(readings, "", levelPred{sensorTemp, ">", 80}).Run(t.Context())
	if !res.Unavailable || res.OK {
		t.Fatalf("no temperature reading: %+v, want unavailable", res)
	}
	if got := res.Data[sensorVoltage]; got != 1.1 {
		t.Errorf("voltage = %v, want the 1.1 V that was read", got)
	}
}

// A level ORs its predicates as the base does: a tier that also names a fan
// predicate still escalates an overheating core whose fan spins normally.
func TestSensorsLevelsOrTheirPredicates(t *testing.T) {
	entry := map[string]any{
		CheckKeyType: CheckTypeSensors,
		sensorTemp:   pred(">", 85),
		sensorFan:    pred("<", 400),
		CheckKeyLevels: map[string]any{
			"critical": map[string]any{sensorTemp: pred(">", 95), sensorFan: pred("<", 100)},
		},
	}
	readings := []SensorReading{
		{Chip: "coretemp", Kind: sensorTemp, Label: "Core 0", Value: 99},
		{Chip: "nct6775", Kind: sensorFan, Label: "fan1", Value: 1500},
	}
	check, err := BuildInline("board", entry, Deps{SensorSampler: func() ([]SensorReading, error) { return readings, nil }})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if res := check.Run(context.Background()); !res.OK || res.Severity != severity.Critical {
		t.Fatalf("99 °C with a healthy fan = ok %v severity %q, want critical", res.OK, res.Severity)
	}
}

func TestSummarizeSensorsCount(t *testing.T) {
	// Count is the total of every input across kinds (2 temp + 2 fan + 1 volt).
	readings := []SensorReading{
		{Kind: "temp", Value: 70}, {Kind: "temp", Value: 85},
		{Kind: "fan", Value: 1500}, {Kind: "fan", Value: 300},
		{Kind: "in", Value: 1.1},
	}
	if got := SummarizeSensors(readings, "", "").Count; got != 5 {
		t.Fatalf("Count = %d, want 5 (2 temp + 2 fan + 1 volt)", got)
	}
}
