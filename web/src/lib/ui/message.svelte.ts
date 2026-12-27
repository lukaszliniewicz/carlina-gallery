export type Action = { label: string; run: () => void };

/** Says what has just happened, for a while, and offers the way back. There is one for the whole page. */
class Message {
  text = $state('');
  actions = $state.raw<Action[]>([]);
  private ends?: ReturnType<typeof setTimeout>;

  say(text: string, ...actions: Action[]) {
    this.text = text;
    this.actions = actions;
    this.wait();
  }

  /** Nobody should have to hurry while they read or reach for the button. */
  hold() {
    clearTimeout(this.ends);
  }

  wait() {
    clearTimeout(this.ends);
    this.ends = setTimeout(() => this.close(), 10_000);
  }

  close() {
    clearTimeout(this.ends);
    this.text = '';
    this.actions = [];
  }
}

export const message = new Message();
