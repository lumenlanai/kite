// xterm.write parses asynchronously; resize is synchronous. Serialize both.
export class TermWriteQueue {
  private jobs: Array<(done: () => void) => void> = []
  private busy = false
  private disposed = false
  private draining = false
  push(job: (done: () => void) => void) {
    if (this.disposed) return
    this.jobs.push(job)
    this.drain()
  }
  private drain() {
    if (this.draining) return
    this.draining = true
    try {
      while (!this.busy && !this.disposed) {
        const job = this.jobs.shift()
        if (!job) break
        this.busy = true
        let completed = false
        job(() => {
          if (completed) return
          completed = true
          this.busy = false
          this.drain()
        })
      }
    } finally {
      this.draining = false
    }
  }

  dispose() { this.disposed = true; this.jobs = [] }
}
