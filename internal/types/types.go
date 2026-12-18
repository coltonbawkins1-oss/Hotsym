package types

type PairedRound struct {
    Round      int
    BenchName  string
    PackageDir string
    BaseNsOp   float64
    HeadNsOp   float64
    BaseBytes  float64
    HeadBytes  float64
    BaseAllocs float64
    HeadAllocs float64
}

type Regression struct {
    BenchName      string
    PackagePath    string
    PackageDir     string
    Metric         string
    BaseMedian     float64
    HeadMedian     float64
    DeltaPct       float64
    RawPValue      float64
    AdjustedPValue float64
}

type HotSymbol struct {
    FunctionName string
    FilePath     string
    Line         int
    BaseFlatPct  float64
    HeadFlatPct  float64
    BaseCumPct   float64
    HeadCumPct   float64
    DeltaFlatVal float64
    DeltaCumVal  float64
    Metric       string
}

type AttributionReport struct {
    Regression Regression
    HotSymbols []HotSymbol
}
