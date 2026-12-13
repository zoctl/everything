package reapi

// What a server and its workers say to each other, which the Remote
// Execution API leaves to each server: these are everything's own.

// MethodWork is a stream a worker opens for each action it can run at
// once: its Hello, then a Job from the server and the worker's Done for
// it, over and over.
const MethodWork = "/everything.Workers/Work"

// A Hello is a worker saying what it is.
type Hello struct {
	Name string
	// Platform is what the worker is: an action runs on it when each of
	// the action's properties is one of these.
	Platform Platform
	// Unsandboxed is a worker running actions without the OS sandbox,
	// whose results aren't cached.
	Unsandboxed bool
}

func (h *Hello) Marshal() []byte {
	var e enc
	e.str(1, h.Name)
	if len(h.Platform) > 0 {
		e.msg(2, h.Platform.Marshal())
	}
	e.boolean(3, h.Unsandboxed)
	return e
}

func UnmarshalHello(b []byte) (*Hello, error) {
	h := &Hello{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 1:
			h.Name = string(data)
		case 2:
			h.Platform, err = UnmarshalPlatform(data)
		case 3:
			h.Unsandboxed = v != 0
		}
		return err
	})
	return h, err
}

// An Archive is a toolchain's archive in the CAS.
type Archive struct {
	Name   string
	Digest Digest
}

// A Job is an action for a worker: its digest, the archives of the
// toolchains it names that the CAS holds, and the instance it was sent
// to, whose action cache has what a client left for the worker.
type Job struct {
	ID       string
	Action   Digest
	Archives []Archive
	Instance string
}

func (j *Job) Marshal() []byte {
	var e enc
	e.str(1, j.ID)
	e.digest(2, j.Action)
	for _, a := range j.Archives {
		var ae enc
		ae.str(1, a.Name)
		ae.digest(2, a.Digest)
		e.msg(3, ae)
	}
	e.str(4, j.Instance)
	return e
}

func UnmarshalJob(b []byte) (*Job, error) {
	j := &Job{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 1:
			j.ID = string(data)
		case 2:
			j.Action, err = UnmarshalDigest(data)
		case 3:
			var a Archive
			err = fields(data, func(num int, v uint64, data []byte) error {
				var err error
				switch num {
				case 1:
					a.Name = string(data)
				case 2:
					a.Digest, err = UnmarshalDigest(data)
				}
				return err
			})
			j.Archives = append(j.Archives, a)
		case 4:
			j.Instance = string(data)
		}
		return err
	})
	return j, err
}

// A Done is how a Job ended: Result is an encoded ActionResult whose
// outputs the worker has uploaded, Status why there's none. Message is
// what the worker has to say besides.
type Done struct {
	ID      string
	Result  []byte
	Status  Status
	Message string
}

func (d *Done) Marshal() []byte {
	var e enc
	e.str(1, d.ID)
	if d.Result != nil {
		e.msg(2, d.Result)
	}
	if d.Status != (Status{}) {
		e.msg(3, d.Status.Marshal())
	}
	e.str(4, d.Message)
	return e
}

func UnmarshalDone(b []byte) (*Done, error) {
	d := &Done{}
	err := fields(b, func(num int, v uint64, data []byte) error {
		var err error
		switch num {
		case 1:
			d.ID = string(data)
		case 2:
			d.Result = data
		case 3:
			d.Status, err = UnmarshalStatus(data)
		case 4:
			d.Message = string(data)
		}
		return err
	})
	return d, err
}
