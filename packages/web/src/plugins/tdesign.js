import {
  Button,
  Checkbox,
  CheckboxGroup,
  ConfigProvider,
  DateRangePicker,
  Dialog,
  Drawer,
  Input,
  Loading,
  MessagePlugin,
  Pagination,
  Popup,
  Progress,
  Select,
  Skeleton,
  Space,
  Table,
  Tag,
  Tooltip,
} from 'tdesign-vue-next';
import 'tdesign-vue-next/es/style/index.css';

const TDESIGN_PLUGINS = [
  Button,
  Checkbox,
  CheckboxGroup,
  ConfigProvider,
  DateRangePicker,
  Dialog,
  Drawer,
  Input,
  Loading,
  MessagePlugin,
  Pagination,
  Popup,
  Progress,
  Select,
  Skeleton,
  Space,
  Table,
  Tag,
  Tooltip,
];

export default (app) => {
  for (const plugin of TDESIGN_PLUGINS) {
    app.use(plugin);
  }
};
