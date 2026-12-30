// Stand-in for the console's copy of `@ainsel/plugin-sdk`, installed from npm
// for the types but never run here. What it stands in for, and how far, is
// worth naming:
//
// The real `usePluginContext` reads the context the console puts around a
// plugin page or slot, and the real primitives render the components the console
// registers with `registerHost` at startup. A component test has neither, so
// this module answers for both: `PluginContext` is a real React context a test
// puts its own fake `api` into (so a request is asserted against that fake, and
// a component that forgot the context fails instead of silently rendering a
// console that is not there), and the primitives render as plain markup. Each
// mock takes exactly the props its console counterpart takes — see ./setup.ts
// for where the mock is installed — and reproduces the `role` the real `Notice`
// sets, because that one is observable to tests and screen readers alike. The
// mocks carry no classes of their own even where the real primitives do
// (`panel`, `notice-err`): those classes are the console's to name, and leaving
// them out keeps an assertion about the classes a component emits testing that
// component and nothing else.
//
// The `data-testid` and `data-variant` attributes below are the mock's own
// hooks for finding a rendered primitive and reading its variant; the real
// primitives carry neither.
import { vi } from 'vitest';
import { createContext, useContext } from 'react';
import type { ReactNode } from 'react';
import type {
  HttpClient,
  PluginContextValue,
  PluginUser,
} from '@ainsel/plugin-sdk';

// The calls this plugin's components make, as mocks every test answers for itself.
// Typed loosely for now: the SDK's own HttpClient answers `any` per path, and the
// reply types land with the api.ts of the task that first asks for one.
export const get =
  vi.fn<
    (
      path: string,
      init?: { query?: Record<string, string> },
    ) => Promise<unknown>
  >();

export const post = vi.fn<(path: string, body?: unknown) => Promise<unknown>>();

// The context `usePluginContext` returns for plugin `memory`. `api` is the client
// the console binds to `/api/v1/plugins/memory/api`, so a component asking for
// `/summaries` asks the same thing the console would send to
// `/api/v1/plugins/memory/api/summaries`. A test that wants its own client passes
// one to `pluginContext`; the default is the module's `get`/`post` mocks.
export const del = vi.fn<(path: string) => Promise<unknown>>();

export const put = vi.fn<(path: string, body?: unknown) => Promise<unknown>>();

const defaultApi = { get, post, put, delete: del } as unknown as HttpClient;

const user: PluginUser = {
  sub: 'u-1',
  username: 'test-user',
  isAdmin: false,
  groups: [],
};

// The context the real SDK exports, as the mock's own: `usePluginContext` below
// reads it, so a test renders its component inside
// `<PluginContext.Provider value={pluginContext(api)}>` exactly as the console
// wraps a page or a slot.
export const PluginContext = createContext<PluginContextValue | null>(null);

export function pluginContext(
  api: HttpClient = defaultApi,
  overrides: Partial<PluginContextValue> = {},
): PluginContextValue {
  return {
    pluginId: 'memory',
    user,
    hub: api,
    api,
    navigate: () => {},
    theme: 'light',
    ...overrides,
  };
}

export function usePluginContext(): PluginContextValue {
  const value = useContext(PluginContext);
  if (value === null) {
    throw new Error(
      'usePluginContext outside a provider: the console wraps every page and slot in one',
    );
  }
  return value;
}

// The one place the mock is stricter than the console: the real primitives
// forward their props to the registered host component, which drops the ones it
// does not name — silently, in production. Here an unnamed prop throws, so a
// component passing one (a `className` on `Notice`, say) fails its test instead
// of quietly rendering nothing with it.
function checkProps(
  name: string,
  props: object,
  taken: readonly string[],
): void {
  const extra = Object.keys(props).filter((prop) => !taken.includes(prop));
  if (extra.length > 0) {
    throw new Error(
      `${name} takes no ${extra.join(', ')} — the console drops it`,
    );
  }
}

// The plugin's markup mounts inside the console's DOM and the manifest declares
// no stylesheet of its own, so every class it names belongs to it alone and is
// prefixed with the plugin id. Enforced here because the console would not
// notice, and a collision with a console class is invisible until it is wrong.
function checkClass(name: string, className: string | undefined): void {
  if (className !== undefined && !className.startsWith('memory-')) {
    throw new Error(
      `${name} className must start with 'memory-', got '${className}'`,
    );
  }
}

type PanelProps = {
  title?: string;
  right?: ReactNode;
  children: ReactNode;
  className?: string;
};

export function Panel(props: PanelProps) {
  checkProps('Panel', props, ['title', 'right', 'children', 'className']);
  const { title, right, children, className } = props;
  checkClass('Panel', className);
  return (
    <section data-testid="panel" className={className}>
      {title ? <h3>{title}</h3> : null}
      {right ? <div>{right}</div> : null}
      {children}
    </section>
  );
}

// The props the real Notice takes — variant and children, nothing else — and
// the role it derives from the variant: a calm info is a status, a warn or an
// err announces itself as an alert.
const NOTICE_ROLE: Record<'info' | 'warn' | 'err', 'status' | 'alert'> = {
  info: 'status',
  warn: 'alert',
  err: 'alert',
};

type NoticeProps = {
  variant?: 'info' | 'warn' | 'err';
  children: ReactNode;
};

export function Notice(props: NoticeProps) {
  checkProps('Notice', props, ['variant', 'children']);
  const { variant = 'info', children } = props;
  return (
    <div
      data-testid="notice"
      data-variant={variant}
      role={NOTICE_ROLE[variant]}
    >
      {children}
    </div>
  );
}

type TagProps = {
  children: ReactNode;
  variant?: 'default' | 'ok' | 'warn' | 'err' | 'stale';
  solid?: boolean;
  className?: string;
};

export function Tag(props: TagProps) {
  checkProps('Tag', props, ['children', 'variant', 'solid', 'className']);
  const { children, variant = 'default', className } = props;
  if (className !== undefined) checkClass('Tag', className);
  return (
    <span data-testid="tag" data-variant={variant} className={className}>
      {children}
    </span>
  );
}

// The console's Dot names a state, not a colour: `state` is required, and the
// only other thing it takes is the label a screen reader hears, since a dot on
// its own says nothing to one.
type DotProps = {
  state: 'ok' | 'warn' | 'err' | 'stale';
  'aria-label'?: string;
};

export function Dot(props: DotProps) {
  checkProps('Dot', props, ['state', 'aria-label']);
  const { state, 'aria-label': label } = props;
  return label ? (
    <span data-testid="dot" data-state={state} role="img" aria-label={label} />
  ) : (
    <span data-testid="dot" data-state={state} />
  );
}

// The console's Button is a <button> with the console's classes: every button
// attribute passes through, and variant/size/type only choose those classes.
type ButtonProps = {
  children: ReactNode;
  onClick?: () => void;
  disabled?: boolean;
  variant?: 'default' | 'primary' | 'danger' | 'ghost';
  size?: 'md' | 'sm';
  type?: 'button' | 'submit' | 'reset';
  className?: string;
  'aria-label'?: string;
};

export function Button(props: ButtonProps) {
  checkProps('Button', props, [
    'children',
    'onClick',
    'disabled',
    'variant',
    'size',
    'type',
    'className',
    'aria-label',
  ]);
  const { children, onClick, disabled, className } = props;
  if (className !== undefined) checkClass('Button', className);
  return (
    <button
      type={props.type ?? 'button'}
      onClick={onClick}
      disabled={disabled}
      className={className}
      aria-label={props['aria-label']}
      data-testid="button"
    >
      {children}
    </button>
  );
}

// The console's Input is a plain <input> carrying the console's classes, so it
// takes whatever an input takes. The handful of attributes the plugin's views
// use are named; anything else would be a prop the mock cannot pass on.
type InputProps = {
  value?: string;
  onChange?: (event: { target: { value: string } }) => void;
  onKeyDown?: (event: { key: string }) => void;
  placeholder?: string;
  type?: string;
  disabled?: boolean;
  className?: string;
  'aria-label'?: string;
};

export function Input(props: InputProps) {
  checkProps('Input', props, [
    'value',
    'onChange',
    'onKeyDown',
    'placeholder',
    'type',
    'disabled',
    'className',
    'aria-label',
  ]);
  const {
    value,
    onChange,
    onKeyDown,
    placeholder,
    type = 'text',
    disabled,
    className,
  } = props;
  if (className !== undefined) checkClass('Input', className);
  return (
    <input
      type={type}
      value={value}
      onChange={onChange}
      onKeyDown={onKeyDown}
      placeholder={placeholder}
      disabled={disabled}
      className={className}
      aria-label={props['aria-label']}
      data-testid="input"
    />
  );
}

// The console's Select is not a list of children: it takes `options`, calls back
// with the next value rather than an event, and adds its own empty option when
// `emptyLabel` is set. A component passing children here would render nothing.
type SelectProps = {
  id?: string;
  value: string;
  onChange: (next: string) => void;
  onFocus?: () => void;
  options: readonly { value: string; label: string; disabled?: boolean }[];
  emptyLabel?: string;
  size?: 'md' | 'sm';
  disabled?: boolean;
  className?: string;
  'aria-label'?: string;
};

export function Select(props: SelectProps) {
  checkProps('Select', props, [
    'id',
    'value',
    'onChange',
    'onFocus',
    'options',
    'emptyLabel',
    'size',
    'disabled',
    'className',
    'aria-label',
  ]);
  const {
    id,
    value,
    onChange,
    onFocus,
    options,
    emptyLabel,
    disabled,
    className,
  } = props;
  if (className !== undefined) checkClass('Select', className);
  return (
    <select
      id={id}
      value={value}
      disabled={disabled}
      className={className}
      aria-label={props['aria-label']}
      onChange={(event) => onChange(event.target.value)}
      onFocus={onFocus}
      data-testid="select"
    >
      {emptyLabel !== undefined ? <option value="">{emptyLabel}</option> : null}
      {options.map((option) => (
        <option
          key={option.value}
          value={option.value}
          disabled={option.disabled}
        >
          {option.label}
        </option>
      ))}
    </select>
  );
}

// The console's Markdown takes `source` (not children) and renders it through
// marked + DOMPurify. Here the text comes out as written: a test that asserts on
// a memory's content asserts on the string the component handed over, which is
// the part the plugin controls.
type MarkdownProps = {
  source: string;
  className?: string;
};

export function Markdown(props: MarkdownProps) {
  checkProps('Markdown', props, ['source', 'className']);
  if (props.className !== undefined) checkClass('Markdown', props.className);
  return (
    <div className={props.className} data-testid="markdown">
      {props.source}
    </div>
  );
}

// The console's Sparkbar is a row of bars from a list of numbers; `alert` marks
// the ones worth colouring. The heights are its own, so the mock renders one
// bar per value and nothing more.
type SparkbarProps = {
  values: number[];
  alert?: boolean;
};

export function Sparkbar(props: SparkbarProps) {
  checkProps('Sparkbar', props, ['values', 'alert']);
  return (
    <div data-testid="sparkbar" data-alert={props.alert === true}>
      {props.values.map((value, index) => (
        <span key={index} data-value={value} />
      ))}
    </div>
  );
}

// The console's RegisterTable is the console's table: rows, columns that say how
// one row becomes cells, and a rowKey. Rendering it as a real table keeps a cell
// findable by its text, which is how a test reaches one column without knowing
// the markup.
type Column<T> = {
  key: string;
  header: ReactNode;
  cell: (row: T) => ReactNode;
  width?: string | number;
  align?: 'left' | 'right' | 'center';
  sortable?: boolean;
};

type RegisterTableProps<T> = {
  rows: readonly T[];
  columns: readonly Column<T>[];
  rowKey: (row: T) => string;
  emptyLabel?: ReactNode;
  rowClassName?: (row: T) => string | undefined;
  withRowNumbers?: boolean;
};

export function RegisterTable<T>(props: RegisterTableProps<T>) {
  checkProps('RegisterTable', props, [
    'rows',
    'columns',
    'rowKey',
    'emptyLabel',
    'rowClassName',
    'withRowNumbers',
  ]);
  const {
    rows,
    columns,
    rowKey,
    emptyLabel,
    rowClassName,
    withRowNumbers = true,
  } = props;
  if (rows.length === 0 && emptyLabel !== undefined) {
    return <div data-testid="register-table-empty">{emptyLabel}</div>;
  }
  return (
    <div data-testid="register-table">
      <table>
        <thead>
          <tr>
            {withRowNumbers ? <th>#</th> : null}
            {columns.map((column) => (
              <th key={column.key}>{column.header}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row, index) => (
            <tr key={rowKey(row)} className={rowClassName?.(row)}>
              {withRowNumbers ? (
                <td>{String(index + 1).padStart(2, '0')}</td>
              ) : null}
              {columns.map((column) => (
                <td key={column.key}>{column.cell(row)}</td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
