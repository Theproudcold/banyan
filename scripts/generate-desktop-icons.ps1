# Run on Windows: powershell -STA -ExecutionPolicy Bypass -File scripts/generate-desktop-icons.ps1
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName WindowsBase, PresentationCore

$root = Split-Path -Parent $PSScriptRoot
$source = Join-Path $root 'assets/brand/banyan-mark.svg'
$mark = New-Object System.Xml.XmlDocument
$mark.Load($source)
$namespaces = [System.Xml.XmlNamespaceManager]::new($mark.NameTable)
$namespaces.AddNamespace('svg', 'http://www.w3.org/2000/svg')
$paths = $mark.SelectNodes('/svg:svg//svg:path', $namespaces)
if ($mark.DocumentElement.GetAttribute('viewBox') -ne '0 0 64 64' -or $paths.Count -ne 6) {
    throw "Unexpected Banyan mark geometry in $source"
}

# The source paths are ordered trunk, aerial roots, horizon, and the three canopy layers.
$geometries = foreach ($path in $paths) {
    # F1 selects the SVG default nonzero fill rule in WPF path syntax.
    [System.Windows.Media.Geometry]::Parse('F1 ' + $path.GetAttribute('d'))
}

function ConvertTo-Color([string]$Hex) {
    [System.Windows.Media.ColorConverter]::ConvertFromString($Hex)
}

function New-Brush([string]$Hex) {
    [System.Windows.Media.SolidColorBrush]::new((ConvertTo-Color $Hex))
}

function Write-IconRaster($Icon, [string]$Output) {
    $rasterSize = 1024
    $resolution = $rasterSize / 64
    $visual = [System.Windows.Media.DrawingVisual]::new()
    $drawing = $visual.RenderOpen()
    $drawing.PushTransform([System.Windows.Media.ScaleTransform]::new($resolution, $resolution))

    $top, $bottom, $border = $Icon.Plate
    $gradient = [System.Windows.Media.LinearGradientBrush]::new(
        (ConvertTo-Color $top), (ConvertTo-Color $bottom),
        [System.Windows.Point]::new(0, 0), [System.Windows.Point]::new(0, 1))
    $gradient.ColorInterpolationMode = 'SRgbLinearInterpolation'
    $edge = [System.Windows.Media.Pen]::new((New-Brush $border), $Icon.BorderWidth)
    $plate = [System.Windows.Rect]::new($Icon.Inset, $Icon.Inset, 64 - 2 * $Icon.Inset, 64 - 2 * $Icon.Inset)
    $drawing.DrawRoundedRectangle($gradient, $edge, $plate, 14, 14)

    # SVG equivalent: translate(32 32.5) scale(s) translate(-32 -31.5).
    $scale = $Icon.Scale
    $treeTransform = [System.Windows.Media.MatrixTransform]::new(
        $scale, 0, 0, $scale, 32 - 32 * $scale, 32.5 - 31.5 * $scale)
    $drawing.PushTransform($treeTransform)
    $trunk, $roots, $middle, $inner = $Icon.Tree
    $drawing.DrawGeometry((New-Brush $trunk), $null, $geometries[0])
    $strokes = @($roots, $trunk)
    for ($index = 0; $index -lt $strokes.Count; $index++) {
        $pen = [System.Windows.Media.Pen]::new((New-Brush $strokes[$index]), $Icon.StrokeWidths[$index])
        $pen.StartLineCap = $pen.EndLineCap = $pen.LineJoin = 'Round'
        $drawing.DrawGeometry($null, $pen, $geometries[$index + 1])
    }
    $drawing.DrawGeometry((New-Brush $roots), $null, $geometries[3])
    $drawing.DrawGeometry((New-Brush $middle), $null, $geometries[4])
    $drawing.DrawGeometry((New-Brush $inner), $null, $geometries[5])
    $drawing.Pop()
    $drawing.Pop()
    $drawing.Close()

    $raster = [System.Windows.Media.Imaging.RenderTargetBitmap]::new(
        $rasterSize, $rasterSize, 96, 96, [System.Windows.Media.PixelFormats]::Pbgra32)
    $raster.Render($visual)
    $encoder = [System.Windows.Media.Imaging.PngBitmapEncoder]::new()
    $encoder.Frames.Add([System.Windows.Media.Imaging.BitmapFrame]::Create($raster))
    $file = [System.IO.File]::Create($Output)
    try { $encoder.Save($file) } finally { $file.Dispose() }
}

$green = @('#184E36', '#1F6B48', '#3A9D6B', '#8FD1AE')
$tray = @{ Inset = 1.5; BorderWidth = 2; Scale = 0.80; StrokeWidths = @(2.6, 2.8) }
$icons = [ordered]@{
    'app' = @{
        Inset = 2; BorderWidth = 1.5; Scale = 0.78; StrokeWidths = @(2.2, 2.35)
        Plate = @('#FDFCF8', '#EFECE2', '#D6D1C2'); Tree = $green
    }
    'tray-ok' = $tray + @{
        Plate = @('#EBF7F0', '#D8ECE1', '#B7D9C6'); Tree = $green
    }
    'tray-warn' = $tray + @{
        Plate = @('#FFF7E8', '#F9E7C4', '#E6C78E'); Tree = @('#7C470A', '#9A5B13', '#C47D22', '#EDC478')
    }
    'tray-paused' = $tray + @{
        Plate = @('#FFF1EE', '#FADCD6', '#E5B4AC'); Tree = @('#8E291C', '#B83B2A', '#D85E4B', '#F0ACA1')
    }
}

$scratch = Join-Path ([System.IO.Path]::GetTempPath()) ('banyan-icons-' + [guid]::NewGuid())
New-Item -ItemType Directory -Path $scratch | Out-Null
try {
    foreach ($name in $icons.Keys) {
        Write-IconRaster $icons[$name] (Join-Path $scratch "$name.png")
    }
    go run (Join-Path $PSScriptRoot 'generate-desktop-icons.go') $scratch (Join-Path $root 'desktop')
    if ($LASTEXITCODE -ne 0) {
        throw "Icon generation failed with exit code $LASTEXITCODE"
    }
}
finally {
    foreach ($name in $icons.Keys) {
        $file = Join-Path $scratch "$name.png"
        if (Test-Path -LiteralPath $file) { Remove-Item -LiteralPath $file }
    }
    Remove-Item -LiteralPath $scratch
}
