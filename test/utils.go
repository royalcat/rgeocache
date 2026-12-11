package test

import (
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/royalcat/osmpbfdb"
	"github.com/royalcat/rgeocache/geoparser"
	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/royalcat/rgeocache/internal/osmrepo/pbf"
	"golang.org/x/exp/mmap"
)

const (
	// Originally downloaded from http://download.geofabrik.de/europe/great-britain/england/greater-london.html
	LondonFileName = "greater-london-140324.osm.pbf"
	LondonFileURL  = "https://gist.githubusercontent.com/paulmach/853d57b83d408480d3b148b07954c110/raw/853f33f4dbe4246915134f1cde8edb30241ecc10/greater-london-140324.osm.pbf"

	// TODO replace with static file
	GreatBritanOsmName = "great-britain-latest.osm.pbf"
	GreatBritanOsmURL  = "https://download.geofabrik.de/europe/great-britain-latest.osm.pbf"
)

func DownloadTestOSMFile(url, fileName string) error {
	if _, err := os.Stat(fileName); os.IsNotExist(err) {
		out, err := os.Create(fileName)
		if err != nil {
			return err
		}
		defer out.Close()

		resp, err := http.Get(url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("test status code invalid: %v", resp.StatusCode)
		}

		if _, err := io.Copy(out, resp.Body); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	return nil
}

func GeneratePoints(input, output, tempDir string) error {
	file, err := mmap.Open(input)
	if err != nil {
		return err
	}
	defer file.Close()

	osmdb, err := osmpbfdb.OpenDB(file, osmpbfdb.Config{
		IndexDir:  tempDir,
		SkipInfo:  true,
		CacheType: osmpbfdb.CacheTypeWeak,
	})
	if err != nil {
		return err
	}
	defer osmdb.Close()

	outputFile, err := os.Create(output)
	if err != nil {
		return err
	}
	defer outputFile.Close()

	config := geoparser.ConfigDefault()
	gg, err := geoparser.NewGeoGen(osmrepo.NewProjector(pbf.New(osmdb), config.PreferredLocalization), config)
	if err != nil {
		return err
	}

	err = gg.ParseOSMData([]geoparser.ParseOutput{{Format: "v2", Writer: outputFile}})
	if err != nil {
		return err
	}

	return nil
}
