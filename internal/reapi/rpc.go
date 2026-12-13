package reapi

// The requests and responses of the Remote Execution API's services,
// ByteStream's, and the two google.longrunning and google.rpc messages
// they use. Only the fields everything reads or sets are here; a field
// it doesn't know is skipped, as protobuf says to.

// The gRPC methods, as paths.
const (
	MethodFindMissingBlobs   = "/build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs"
	MethodBatchUpdateBlobs   = "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchUpdateBlobs"
	MethodBatchReadBlobs     = "/build.bazel.remote.execution.v2.ContentAddressableStorage/BatchReadBlobs"
	MethodGetTree            = "/build.bazel.remote.execution.v2.ContentAddressableStorage/GetTree"
	MethodGetActionResult    = "/build.bazel.remote.execution.v2.ActionCache/GetActionResult"
	MethodUpdateActionResult = "/build.bazel.remote.execution.v2.ActionCache/UpdateActionResult"
	MethodExecute            = "/build.bazel.remote.execution.v2.Execution/Execute"
	MethodWaitExecution      = "/build.bazel.remote.execution.v2.Execution/WaitExecution"
	MethodGetCapabilities    = "/build.bazel.remote.execution.v2.Capabilities/GetCapabilities"
	MethodRead               = "/google.bytestream.ByteStream/Read"
	MethodWrite              = "/google.bytestream.ByteStream/Write"
	MethodQueryWriteStatus   = "/google.bytestream.ByteStream/QueryWriteStatus"
)

// The DigestFunction values a server here takes. Actions run with
// SHA-256 alone, which is all this client speaks.
const (
	SHA256 = 1
	SHA384 = 5
	SHA512 = 6
)

// ZSTD is Compressor.ZSTD.
const ZSTD = 1

// The stages of an execution.
const (
	StageCacheCheck = 1
	StageQueued     = 2
	StageExecuting  = 3
	StageCompleted  = 4
)

const (
	typeMetadata = "type.googleapis.com/build.bazel.remote.execution.v2.ExecuteOperationMetadata"
	typeResponse = "type.googleapis.com/build.bazel.remote.execution.v2.ExecuteResponse"
)

// msg writes an embedded message, empty or not.
func (e *enc) msg(num int, b []byte) { e.bytes(num, b) }

// data writes a singular bytes field, left out when empty.
func (e *enc) data(num int, b []byte) {
	if len(b) > 0 {
		e.bytes(num, b)
	}
}

// A Status is google.rpc.Status, without its details.
type Status struct {
	Code    int32
	Message string
}

func (s Status) Marshal() []byte {
	var e enc
	e.varint(1, uint64(s.Code))
	e.str(2, s.Message)
	return e
}

func UnmarshalStatus(b []byte) (Status, error) {
	var s Status
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			s.Code = int32(v)
		case 2:
			s.Message = string(data)
		}
		return nil
	})
	return s, err
}

// A BlobsRequest is a FindMissingBlobsRequest or a BatchReadBlobsRequest:
// an instance and digests. Func is the digest function, 0 when unsaid.
// Compressors are the ones a read takes blobs in, besides none.
type BlobsRequest struct {
	Instance    string
	Digests     []Digest
	Func        int32
	Compressors []byte
}

func (r *BlobsRequest) marshal(funcField int) []byte {
	var e enc
	e.str(1, r.Instance)
	for _, d := range r.Digests {
		e.msg(2, d.Marshal())
	}
	e.varint(funcField, uint64(r.Func))
	return e
}

// MarshalFindMissing encodes r as a FindMissingBlobsRequest.
func (r *BlobsRequest) MarshalFindMissing() []byte { return r.marshal(3) }

// MarshalBatchRead encodes r as a BatchReadBlobsRequest.
func (r *BlobsRequest) MarshalBatchRead() []byte {
	e := enc(r.marshal(4))
	if len(r.Compressors) > 0 {
		e.bytes(3, r.Compressors)
	}
	return e
}

func unmarshalBlobsRequest(b []byte, funcField int) (*BlobsRequest, error) {
	r := &BlobsRequest{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch {
		case num == 1:
			r.Instance = string(data)
		case num == 2:
			d, err := UnmarshalDigest(data)
			r.Digests = append(r.Digests, d)
			return err
		case num == funcField:
			r.Func = int32(v)
		case num == 3:
			r.Compressors = append(r.Compressors, enums(v, data)...)
		}
		return nil
	})
	return r, err
}

func UnmarshalFindMissing(b []byte) (*BlobsRequest, error) { return unmarshalBlobsRequest(b, 3) }
func UnmarshalBatchRead(b []byte) (*BlobsRequest, error)   { return unmarshalBlobsRequest(b, 4) }

// MarshalMissing encodes a FindMissingBlobsResponse.
func MarshalMissing(ds []Digest) []byte {
	var e enc
	for _, d := range ds {
		e.msg(2, d.Marshal())
	}
	return e
}

func UnmarshalMissing(b []byte) ([]Digest, error) {
	var ds []Digest
	err := fields(b, func(num int, v uint64, data []byte) error {
		if num != 2 {
			return nil
		}
		d, err := UnmarshalDigest(data)
		ds = append(ds, d)
		return err
	})
	return ds, err
}

// A Blob is one blob of a batch: its data in a request or a read's
// response, its status in a response. Compressor is what the data went
// through, 0 for the blob as it is.
type Blob struct {
	Digest     Digest
	Data       []byte
	Status     Status
	Compressor int32
}

// A BatchUpdateBlobsRequest sends blobs.
type BatchUpdateBlobsRequest struct {
	Instance string
	Blobs    []Blob
	Func     int32
}

func (r *BatchUpdateBlobsRequest) Marshal() []byte {
	var e enc
	e.str(1, r.Instance)
	for _, b := range r.Blobs {
		var be enc
		be.msg(1, b.Digest.Marshal())
		be.data(2, b.Data)
		be.varint(3, uint64(b.Compressor))
		e.msg(2, be)
	}
	e.varint(5, uint64(r.Func))
	return e
}

func UnmarshalBatchUpdateBlobsRequest(b []byte) (*BatchUpdateBlobsRequest, error) {
	r := &BatchUpdateBlobsRequest{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			r.Instance = string(data)
		case 2:
			var bl Blob
			err := fields(data, func(num int, v uint64, data []byte) error {
				var err error
				switch num {
				case 1:
					bl.Digest, err = UnmarshalDigest(data)
				case 2:
					bl.Data = data
				case 3:
					bl.Compressor = int32(v)
				}
				return err
			})
			r.Blobs = append(r.Blobs, bl)
			return err
		case 5:
			r.Func = int32(v)
		}
		return nil
	})
	return r, err
}

// MarshalBatchUpdateResponse encodes a BatchUpdateBlobsResponse: each
// blob's digest and status.
func MarshalBatchUpdateResponse(blobs []Blob) []byte {
	var e enc
	for _, b := range blobs {
		var be enc
		be.msg(1, b.Digest.Marshal())
		be.msg(2, b.Status.Marshal())
		e.msg(1, be)
	}
	return e
}

// MarshalBatchReadResponse encodes a BatchReadBlobsResponse: each blob's
// digest, data and status.
func MarshalBatchReadResponse(blobs []Blob) []byte {
	var e enc
	for _, b := range blobs {
		var be enc
		be.msg(1, b.Digest.Marshal())
		be.data(2, b.Data)
		be.msg(3, b.Status.Marshal())
		be.varint(4, uint64(b.Compressor))
		e.msg(1, be)
	}
	return e
}

func unmarshalBatchResponse(b []byte, statusField int) ([]Blob, error) {
	var blobs []Blob
	err := fields(b, func(num int, v uint64, data []byte) error {
		if num != 1 {
			return nil
		}
		var bl Blob
		err := fields(data, func(num int, v uint64, data []byte) error {
			var err error
			switch {
			case num == 1:
				bl.Digest, err = UnmarshalDigest(data)
			case num == statusField:
				bl.Status, err = UnmarshalStatus(data)
			case num == 2:
				bl.Data = data
			case num == 4:
				bl.Compressor = int32(v)
			}
			return err
		})
		blobs = append(blobs, bl)
		return err
	})
	return blobs, err
}

func UnmarshalBatchUpdateResponse(b []byte) ([]Blob, error) { return unmarshalBatchResponse(b, 2) }
func UnmarshalBatchReadResponse(b []byte) ([]Blob, error)   { return unmarshalBatchResponse(b, 3) }

// A GetTreeRequest asks for a directory and every one below it.
type GetTreeRequest struct {
	Instance  string
	Root      Digest
	PageSize  int32
	PageToken string
	Func      int32
}

func (r *GetTreeRequest) Marshal() []byte {
	var e enc
	e.str(1, r.Instance)
	e.digest(2, r.Root)
	e.varint(3, uint64(r.PageSize))
	e.str(4, r.PageToken)
	e.varint(5, uint64(r.Func))
	return e
}

func UnmarshalGetTreeRequest(b []byte) (*GetTreeRequest, error) {
	r := &GetTreeRequest{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 1:
			r.Instance = string(data)
		case 2:
			r.Root, err = UnmarshalDigest(data)
		case 3:
			r.PageSize = int32(v)
		case 4:
			r.PageToken = string(data)
		case 5:
			r.Func = int32(v)
		}
		return err
	})
	return r, err
}

// A GetTreeResponse is a page of directories, each still encoded: a
// directory's digest is of the bytes it came in.
type GetTreeResponse struct {
	Directories   [][]byte
	NextPageToken string
}

func (r *GetTreeResponse) Marshal() []byte {
	var e enc
	for _, d := range r.Directories {
		e.msg(1, d)
	}
	e.str(2, r.NextPageToken)
	return e
}

func UnmarshalGetTreeResponse(b []byte) (*GetTreeResponse, error) {
	r := &GetTreeResponse{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			r.Directories = append(r.Directories, data)
		case 2:
			r.NextPageToken = string(data)
		}
		return nil
	})
	return r, err
}

// An ActionRequest is a GetActionResultRequest, an
// UpdateActionResultRequest (with Result, an encoded ActionResult) or an
// ExecuteRequest (with SkipCacheLookup).
type ActionRequest struct {
	Instance        string
	Action          Digest
	Result          []byte
	SkipCacheLookup bool
	Func            int32
}

func (r *ActionRequest) MarshalGet() []byte {
	var e enc
	e.str(1, r.Instance)
	e.digest(2, r.Action)
	e.varint(6, uint64(r.Func))
	return e
}

func (r *ActionRequest) MarshalUpdate() []byte {
	var e enc
	e.str(1, r.Instance)
	e.digest(2, r.Action)
	e.msg(3, r.Result)
	e.varint(5, uint64(r.Func))
	return e
}

func (r *ActionRequest) MarshalExecute() []byte {
	var e enc
	e.str(1, r.Instance)
	e.boolean(3, r.SkipCacheLookup)
	e.digest(6, r.Action)
	e.varint(9, uint64(r.Func))
	return e
}

func unmarshalActionRequest(b []byte, action, result, skip, fn int) (*ActionRequest, error) {
	r := &ActionRequest{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch {
		case num == 1:
			r.Instance = string(data)
		case num == action:
			r.Action, err = UnmarshalDigest(data)
		case num == result:
			r.Result = data
		case num == skip:
			r.SkipCacheLookup = v != 0
		case num == fn:
			r.Func = int32(v)
		}
		return err
	})
	return r, err
}

func UnmarshalGetActionResult(b []byte) (*ActionRequest, error) {
	return unmarshalActionRequest(b, 2, -1, -1, 6)
}

func UnmarshalUpdateActionResult(b []byte) (*ActionRequest, error) {
	return unmarshalActionRequest(b, 2, 3, -1, 5)
}

func UnmarshalExecute(b []byte) (*ActionRequest, error) {
	return unmarshalActionRequest(b, 6, -1, 3, 9)
}

// MarshalName encodes a message whose one field is a name: a
// WaitExecutionRequest, a QueryWriteStatusRequest.
func MarshalName(name string) []byte {
	var e enc
	e.str(1, name)
	return e
}

func UnmarshalName(b []byte) (string, error) {
	var name string
	err := fields(b, func(num int, v uint64, data []byte) error {
		if num == 1 {
			name = string(data)
		}
		return nil
	})
	return name, err
}

// An ExecuteResponse is how an execution ended: Result is an encoded
// ActionResult, Status why there isn't one, or why it's a failure.
type ExecuteResponse struct {
	Result  []byte
	Cached  bool
	Status  Status
	Message string
}

func (r *ExecuteResponse) Marshal() []byte {
	var e enc
	if r.Result != nil {
		e.msg(1, r.Result)
	}
	e.boolean(2, r.Cached)
	if r.Status != (Status{}) {
		e.msg(3, r.Status.Marshal())
	}
	e.str(5, r.Message)
	return e
}

func UnmarshalExecuteResponse(b []byte) (*ExecuteResponse, error) {
	r := &ExecuteResponse{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 1:
			r.Result = data
		case 2:
			r.Cached = v != 0
		case 3:
			r.Status, err = UnmarshalStatus(data)
		case 5:
			r.Message = string(data)
		}
		return err
	})
	return r, err
}

// An Operation is google.longrunning.Operation for an execution: its
// stage while it runs, its response or an error once it's done.
type Operation struct {
	Name     string
	Stage    int32
	Action   Digest
	Done     bool
	Error    *Status
	Response *ExecuteResponse
}

func anyOf(typeURL string, value []byte) []byte {
	var e enc
	e.str(1, typeURL)
	e.data(2, value)
	return e
}

func (o *Operation) Marshal() []byte {
	var e enc
	e.str(1, o.Name)
	var m enc
	m.varint(1, uint64(o.Stage))
	m.digest(2, o.Action)
	e.msg(2, anyOf(typeMetadata, m))
	e.boolean(3, o.Done)
	if o.Error != nil {
		e.msg(4, o.Error.Marshal())
	}
	if o.Response != nil {
		e.msg(5, anyOf(typeResponse, o.Response.Marshal()))
	}
	return e
}

func unmarshalAny(b []byte, typeURL string) ([]byte, error) {
	var url string
	var value []byte
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			url = string(data)
		case 2:
			value = data
		}
		return nil
	})
	if err == nil && url != typeURL {
		err = errBad
	}
	return value, err
}

func UnmarshalOperation(b []byte) (*Operation, error) {
	o := &Operation{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			o.Name = string(data)
		case 2:
			m, err := unmarshalAny(data, typeMetadata)
			if err != nil {
				return nil // someone else's metadata
			}
			return fields(m, func(num int, v uint64, data []byte) error {
				var err error
				switch num {
				case 1:
					o.Stage = int32(v)
				case 2:
					o.Action, err = UnmarshalDigest(data)
				}
				return err
			})
		case 3:
			o.Done = v != 0
		case 4:
			s, err := UnmarshalStatus(data)
			o.Error = &s
			return err
		case 5:
			m, err := unmarshalAny(data, typeResponse)
			if err != nil {
				return err
			}
			o.Response, err = UnmarshalExecuteResponse(m)
			return err
		}
		return nil
	})
	return o, err
}

// Capabilities are a server's: whether it has an action cache to write
// and workers to run actions, and how big a batch may be.
type Capabilities struct {
	Exec          bool
	UpdateActions bool
	MaxBatch      int64
	// Functions are the digest functions the cache takes: SHA-256
	// alone when there's none.
	Functions []byte
	// Zstd is a cache that takes and hands out zstd-compressed blobs.
	Zstd bool
}

func semver(major int) []byte {
	var e enc
	e.varint(1, uint64(major))
	return e
}

// Marshal encodes c as ServerCapabilities: symlinks with relative
// targets only, actions with SHA-256, API versions 2.0 to 2.3.
func (c *Capabilities) Marshal() []byte {
	// Repeated enums are packed: one byte each here.
	funcs := c.Functions
	if len(funcs) == 0 {
		funcs = []byte{SHA256}
	}
	var cache enc
	cache.bytes(1, funcs)
	var update enc
	update.boolean(1, c.UpdateActions)
	cache.msg(2, update)
	cache.varint(4, uint64(c.MaxBatch))
	cache.varint(5, 1) // SymlinkAbsolutePathStrategy.DISALLOWED
	if c.Zstd {
		cache.bytes(6, []byte{ZSTD})
		cache.bytes(7, []byte{ZSTD})
	}
	var ex enc
	ex.varint(1, SHA256)
	ex.boolean(2, c.Exec)
	ex.bytes(5, []byte{SHA256})
	var e enc
	e.msg(1, cache)
	e.msg(2, ex)
	e.msg(4, semver(2))
	high := enc(semver(2))
	high.varint(2, 3)
	e.msg(5, high)
	return e
}

// enums returns the values of a repeated enum field, packed (data) or
// one at a time (v), each of them small.
func enums(v uint64, data []byte) []byte {
	if data != nil {
		return data
	}
	return []byte{byte(v)}
}

func UnmarshalCapabilities(b []byte) (*Capabilities, error) {
	c := &Capabilities{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			return fields(data, func(num int, v uint64, data []byte) error {
				switch num {
				case 1:
					c.Functions = append(c.Functions, enums(v, data)...)
				case 2:
					return fields(data, func(num int, v uint64, data []byte) error {
						if num == 1 {
							c.UpdateActions = v != 0
						}
						return nil
					})
				case 4:
					c.MaxBatch = int64(v)
				case 6:
					for _, e := range enums(v, data) {
						c.Zstd = c.Zstd || e == ZSTD
					}
				}
				return nil
			})
		case 2:
			return fields(data, func(num int, v uint64, data []byte) error {
				if num == 2 {
					c.Exec = v != 0
				}
				return nil
			})
		}
		return nil
	})
	return c, err
}

// A ReadRequest is ByteStream's: a resource from an offset, Limit bytes
// of it or all when 0.
type ReadRequest struct {
	Resource string
	Offset   int64
	Limit    int64
}

func (r *ReadRequest) Marshal() []byte {
	var e enc
	e.str(1, r.Resource)
	e.varint(2, uint64(r.Offset))
	e.varint(3, uint64(r.Limit))
	return e
}

func UnmarshalReadRequest(b []byte) (*ReadRequest, error) {
	r := &ReadRequest{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			r.Resource = string(data)
		case 2:
			r.Offset = int64(v)
		case 3:
			r.Limit = int64(v)
		}
		return nil
	})
	return r, err
}

// MarshalReadResponse encodes a ReadResponse: a piece of the resource.
func MarshalReadResponse(data []byte) []byte {
	var e enc
	e.data(10, data)
	return e
}

func UnmarshalReadResponse(b []byte) ([]byte, error) {
	var out []byte
	err := fields(b, func(num int, v uint64, data []byte) error {
		if num == 10 {
			out = data
		}
		return nil
	})
	return out, err
}

// A WriteRequest is a piece of a resource being written. Resource is
// set on the first of a stream, Finish on the last.
type WriteRequest struct {
	Resource string
	Offset   int64
	Finish   bool
	Data     []byte
}

func (r *WriteRequest) Marshal() []byte {
	var e enc
	e.str(1, r.Resource)
	e.varint(2, uint64(r.Offset))
	e.boolean(3, r.Finish)
	e.data(10, r.Data)
	return e
}

func UnmarshalWriteRequest(b []byte) (*WriteRequest, error) {
	r := &WriteRequest{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			r.Resource = string(data)
		case 2:
			r.Offset = int64(v)
		case 3:
			r.Finish = v != 0
		case 10:
			r.Data = data
		}
		return nil
	})
	return r, err
}

// MarshalWritten encodes a WriteResponse or a QueryWriteStatusResponse:
// how much of the resource is there, and for the second whether that's
// all of it.
func MarshalWritten(size int64, complete bool) []byte {
	var e enc
	e.varint(1, uint64(size))
	e.boolean(2, complete)
	return e
}

func UnmarshalWritten(b []byte) (size int64, complete bool, err error) {
	err = fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			size = int64(v)
		case 2:
			complete = v != 0
		}
		return nil
	})
	return size, complete, err
}
