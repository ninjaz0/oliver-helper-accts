package testutil

// WeeklyReplay is shared by the pure replay and the HTTP test. Two equal
// readings coalesce, the computer sleeps overnight, and the first reading
// is taken in the very second service starts. Times are minutes from then.
var WeeklyReplay = []struct {
	Minute      int64
	Left        float64
	EmptyMinute int64 // zero until the first warning
}{
	{0, 100, 0}, {10, 100, 0}, {600, 80, 0},
	{1440, 80, 0}, {1450, 80, 0}, {2160, 52, 0},
	{2880, 52, 0}, {3000, 40, 5000},
}
