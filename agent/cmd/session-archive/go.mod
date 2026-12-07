module omp.local/session-archive

go 1.26.5

require (
	github.com/facebookincubator/go-belt v0.0.0-20250308011339-62fb7027b11f
	github.com/sirupsen/logrus v1.9.3
	github.com/stretchr/testify v1.12.1
	golang.org/x/sys v0.50.0
)

require (
	github.com/go-ng/slices v0.0.0-20230703171042-6195d35636a2 // indirect
	github.com/go-ng/sort v0.0.0-20220617173827-2cc7cd04f7c7 // indirect
	github.com/go-ng/xatomic v0.0.0-20230519181013-85c0ec87e55f // indirect
	github.com/go-ng/xsort v0.0.0-20220617174223-1d146907bccc // indirect
	github.com/google/uuid v1.6.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/exp v0.0.0-20230519143937-03e91628a987 // indirect
)

require omp.local/unmetrecord v0.0.0

replace omp.local/unmetrecord => ../unmetrecord

require omp.local/stockbuild v0.0.0

replace omp.local/stockbuild => ../stockbuild
