package workers

import (
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	pipelines "github.com/tbal999/pipelines"
	"gopkg.in/yaml.v2"
)

type Deduper struct {
	SourceFolder string
}

func (w *Deduper) Clone() pipelines.Worker {
	clone := *w

	return &clone
}

func (w *Deduper) Initialise(configBytes []byte) error {
	if err := yaml.Unmarshal(configBytes, &w); err != nil {
		return err
	}

	return os.MkdirAll(w.SourceFolder, 0o755)
}

func (w *Deduper) Close() error {
	log.Println("Deduper stopped")
	return nil
}

func (w *Deduper) Action(input []byte) ([]byte, bool, error) {
	hash := md5.Sum(input)

	fileName := filepath.Join(w.SourceFolder, hex.EncodeToString(hash[:]))

	// O_EXCL makes check-and-create one step, so two workers can't both
	// treat the same event as new.
	file, err := os.OpenFile(fileName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	_, err = file.Write(input)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}

	return input, true, err
}
