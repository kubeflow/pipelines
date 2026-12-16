import { Preview } from '@storybook/react-vite';

import 'src/build/tailwind.output.css';

const preview: Preview = {
  parameters: {
    controls: {
      matchers: {
        color: /(background|color)$/i,
        date: /Date$/,
      },
    },
  },
};

export default preview;
