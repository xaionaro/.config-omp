module omp.local/omp-hosted

go 1.26.5

require (
	github.com/creack/pty v1.1.23
	github.com/facebookincubator/go-belt v0.0.0-20250308011339-62fb7027b11f
	github.com/fsnotify/fsnotify v1.9.0
	github.com/stretchr/testify v1.12.1
	github.com/xaionaro-go/observability v0.0.0-20251102143534-3aeb2a25e57d
	golang.org/x/sys v0.50.0
	golang.org/x/term v0.47.0
)

require (
	github.com/DataDog/gostackparse v0.7.0 // indirect
	github.com/go-ng/slices v0.0.0-20230703171042-6195d35636a2 // indirect
	github.com/go-ng/sort v0.0.0-20220617173827-2cc7cd04f7c7 // indirect
	github.com/go-ng/xatomic v0.0.0-20230519181013-85c0ec87e55f // indirect
	github.com/go-ng/xsort v0.0.0-20220617174223-1d146907bccc // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/huandu/go-tls v0.0.0-20200109070953-6f75fb441850 // indirect
	github.com/klauspost/cpuid/v2 v2.2.7 // indirect
	github.com/phuslu/goid v1.0.1 // indirect
	github.com/sirupsen/logrus v1.9.3 // indirect
	github.com/xaionaro-go/gorex v0.0.0-20241010205749-bcd59d639c4d // indirect
	github.com/xaionaro-go/logrustash v0.0.0-20240804141650-d48034780a5f // indirect
	github.com/xaionaro-go/object v0.0.0-20241026212449-753ce10ec94c // indirect
	github.com/xaionaro-go/spinlock v0.0.0-20200518175509-30e6d1ce68a1 // indirect
	github.com/xaionaro-go/unsafetools v0.0.0-20241024014258-a46e1ce3763e // indirect
	github.com/xaionaro-go/xsync v0.0.0-20250111141039-3e7f31b1a2c6 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/exp v0.0.0-20240823005443-9b4947da3948 // indirect
	lukechampine.com/blake3 v1.3.0 // indirect
)

require omp.local/unmetrecord v0.0.0

replace omp.local/unmetrecord => ../unmetrecord

require (
	github.com/coreos/go-systemd/v22 v22.7.0
	github.com/godbus/dbus/v5 v5.1.0
	omp.local/stockbuild v0.0.0
)

replace omp.local/stockbuild => ../stockbuild
